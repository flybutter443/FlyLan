package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Profile is one quality level. Every viewer watches exactly one of them; a
// profile's encoder only runs while somebody watches it.
type Profile struct {
	Name  string // "low" | "high"
	Width int    // maximum output width; never upscaled
	FPS   int
	Kbps  int
	// NoMouse leaves the pointer out of the picture: a controlling page
	// draws the cursor itself, without the video's delay.
	NoMouse bool
}

// Encoders in the order they are tried. The first one that can encode a few
// frames on this machine wins; h264_mf uses Windows Media Foundation hardware
// encoders (Intel iGPU, AMD, older NVIDIA); libx264 (CPU) always works.
var encoderOrder = []string{"h264_nvenc", "h264_amf", "h264_qsv", "h264_mf", "libx264"}

// supportsD3D11ZeroCopy reports whether encoder directly accepts AV_PIX_FMT_D3D11
// (NV12) frames produced by ddagrab -> scale_d3d11 without a CPU hwdownload.
func supportsD3D11ZeroCopy(encoder string) bool {
	switch encoder {
	case "h264_nvenc", "h264_amf", "h264_mf":
		return true
	default:
		return false
	}
}

// Capture sources in the order they are tried on each platform.
// On Windows, ddagrab_gpu runs DXGI desktop duplication + D3D11 VideoProcessor
// hardware scaling/color-conversion (scale_d3d11) directly in VRAM, feeding
// NVENC/AMF/MF encoders with zero CPU download (and downloading compact NV12
// for libx264). If a driver, hybrid-GPU setup, or custom ffmpeg lacks
// scale_d3d11 / D3D11 encoder interop, Stream.run automatically falls back to
// ddagrab (CPU hwdownload + swscale) and then gdigrab.
func defaultSourcesFor(encoder string) []string {
	if runtime.GOOS == "windows" {
		if isNativeEncoder(encoder) {
			return []string{nativeSource, "ddagrab_gpu", "ddagrab", "gdigrab"}
		}
		if supportsD3D11ZeroCopy(encoder) || encoder == "libx264" {
			return []string{"ddagrab_gpu", "ddagrab", "gdigrab"}
		}
		return []string{"ddagrab", "gdigrab"}
	}
	return []string{"test"}
}

// FindFFmpeg returns the ffmpeg next to the agent binary, else the one on PATH.
func FindFFmpeg(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	name := "ffmpeg"
	if runtime.GOOS == "windows" {
		name = "ffmpeg.exe"
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return exec.LookPath(name)
}

func pixFmt(encoder string) string {
	if encoder == "libx264" {
		return "yuv420p"
	}
	return "nv12"
}

func encoderArgs(encoder string, p Profile) []string {
	b := strconv.Itoa(p.Kbps) + "k"
	g := strconv.Itoa(p.FPS) // one keyframe a second: a new viewer waits at most that long
	switch encoder {
	case "h264_nvenc":
		return []string{"-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1", "-delay", "0",
			"-rc", "cbr", "-b:v", b, "-maxrate", b, "-bufsize", b, "-g", g, "-bf", "0", "-profile:v", "baseline"}
	case "h264_amf":
		return []string{"-c:v", "h264_amf", "-usage", "ultralowlatency", "-quality", "speed",
			"-rc", "cbr", "-b:v", b, "-maxrate", b, "-bufsize", b, "-g", g, "-profile:v", "constrained_baseline"}
	case "h264_qsv":
		return []string{"-c:v", "h264_qsv", "-preset", "veryfast", "-async_depth", "1",
			"-b:v", b, "-maxrate", b, "-bufsize", b, "-g", g, "-bf", "0", "-profile:v", "baseline"}
	case "h264_mf":
		// Windows Media Foundation hardware encoder (Intel QSV / AMD / NVIDIA).
		// hw_encoding=true refuses slow software MFTs so CPU-only PCs use libx264.
		return []string{"-c:v", "h264_mf", "-hw_encoding", "true", "-rate_control", "cbr",
			"-scenario", "display_remoting", "-flags", "+low_delay",
			"-b:v", b, "-maxrate", b, "-g", g, "-bf", "0"}
	default:
		// Tighter 0.5 s VBV buffer and 2 s keyframe interval keep dragging
		// smooth on CPU-encoded PCs without blowing up WebRTC's jitter buffer.
		buf := strconv.Itoa(max(p.Kbps/2, 200)) + "k"
		g2 := strconv.Itoa(max(p.FPS*2, 30))
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-profile:v", "baseline",
			"-b:v", b, "-maxrate", b, "-bufsize", buf, "-g", g2, "-keyint_min", g2, "-sc_threshold", "0"}
	}
}

// captureArgs returns how the picture comes in. ddagrab is a source filter
// and runs inside -filter_complex: as a "-f lavfi" input ffmpeg 7+ would put
// a demuxer queue of 8 frames plus a decoder in front of the encoder, and a
// CPU encoder that cannot keep up lets that queue fill — about half a second
// of delay. Inside the filter graph only the encoder's own two-frame queue
// is left. The returned chain is what follows the source in the graph.
func captureArgs(source string, fps int, mouse bool) (in []string, graphSrc, prefix string) {
	f := strconv.Itoa(fps)
	m := "1"
	if !mouse {
		m = "0"
	}
	switch source {
	case "ddagrab_gpu":
		return nil, "ddagrab=output_idx=0:draw_mouse=" + m + ":framerate=" + f, ""
	case "ddagrab":
		return nil, "ddagrab=output_idx=0:draw_mouse=" + m + ":framerate=" + f, "hwdownload,format=bgra,"
	case "gdigrab":
		return []string{"-f", "gdigrab", "-framerate", f, "-draw_mouse", m, "-i", "desktop"}, "", ""
	default: // test: paced and stamped like ddagrab (needs a full ffmpeg)
		return nil, "testsrc2=size=1920x1080:rate=" + f + ",realtime,setpts='(RTCTIME-RTCSTART)/(TB*1000000)'", ""
	}
}

// gpuScaleFilter builds the D3D11 hardware scaling and BGRA->NV12 conversion
// filter. scale_d3d11 evaluates width and height expressions without applying
// -2 aspect-ratio adjustment, so both dimensions are computed explicitly as
// proportional even integers that never upscale past the input width.
func gpuScaleFilter(maxWidth int) string {
	w := strconv.Itoa(maxWidth)
	return "scale_d3d11=width='trunc(min(" + w + ",iw)/2)*2':height='trunc(ih*min(" + w + ",iw)/iw/2)*2':format=nv12"
}

// BuildArgs is the full ffmpeg command line for one profile. The output is
// FLV on stdout: every tag is exactly one encoded frame, so frames can be
// forwarded the moment they are written, without waiting for the next one.
// Frame timestamps are capture times (ddagrab and gdigrab both stamp the
// wall clock), which is what the encode-delay measurement relies on.
func BuildArgs(source, encoder string, p Profile) []string {
	in, graphSrc, prefix := captureArgs(source, p.FPS, !p.NoMouse)
	w := strconv.Itoa(p.Width)
	var chain string
	if source == "ddagrab_gpu" {
		switch {
		case supportsD3D11ZeroCopy(encoder):
			// Full GPU zero-copy: DXGI capture -> D3D11 VideoProcessor resize/NV12 -> HW encoder.
			chain = gpuScaleFilter(p.Width)
		case encoder == "libx264":
			// GPU resize + BGRA->NV12 before downloading compact NV12 to system RAM for x264.
			chain = gpuScaleFilter(p.Width) + ",hwdownload,format=nv12"
		default:
			// Defensive fallback for encoders that do not consume D3D11 surfaces directly.
			chain = "hwdownload,format=bgra,scale=w='trunc(min(" + w + ",iw)/2)*2':h=-2:flags=" + scaleFlags(encoder) + ",format=" + pixFmt(encoder)
		}
	} else {
		chain = prefix + "scale=w='trunc(min(" + w + ",iw)/2)*2':h=-2:flags=" + scaleFlags(encoder) + ",format=" + pixFmt(encoder)
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-fflags", "nobuffer"}
	if graphSrc != "" {
		args = append(args, "-filter_complex", graphSrc+","+chain+"[v]", "-map", "[v]")
	} else {
		args = append(args, in...)
		args = append(args, "-vf", chain)
	}
	args = append(args, encoderArgs(encoder, p)...)
	args = append(args, "-an", "-f", "flv", "-flvflags", "no_duration_filesize", "-flush_packets", "1", "pipe:1")
	return args
}

// scaleFlags: with a CPU encoder every millisecond counts, and the
// colour conversion is done by the same CPU.
func scaleFlags(encoder string) string {
	if encoder == "libx264" {
		return "fast_bilinear"
	}
	return "bilinear"
}

// ProbeEncoder picks the first encoder in encoderOrder that works here.
func ProbeEncoder(ctx context.Context, ffmpeg string, logf func(string, ...any)) string {
	for _, enc := range encoderOrder {
		args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=black:s=640x360:r=30", "-frames:v", "10",
			"-vf", "format=" + pixFmt(enc)}
		args = append(args, encoderArgs(enc, Profile{Width: 640, FPS: 30, Kbps: 1000})...)
		args = append(args, "-f", "null", "-")
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		cmd := exec.CommandContext(cctx, ffmpeg, args...)
		hideWindow(cmd)
		out, err := cmd.CombinedOutput()
		cancel()
		if err == nil {
			logf("encoder %s works", enc)
			return enc
		}
		logf("encoder %s unavailable: %v %s", enc, err, firstLine(string(out)))
	}
	return "libx264"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// String is the profile as the flags take it, "WIDTHxFPSxKBPS".
func (p Profile) String() string { return fmt.Sprintf("%dx%dx%d", p.Width, p.FPS, p.Kbps) }

// ParseProfile parses "WIDTHxFPSxKBPS", e.g. "960x30x2000".
func ParseProfile(name, s string) (Profile, error) {
	parts := strings.Split(s, "x")
	if len(parts) != 3 {
		return Profile{}, fmt.Errorf("%s: want WIDTHxFPSxKBPS, got %q", name, s)
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v <= 0 {
			return Profile{}, fmt.Errorf("%s: bad number %q", name, p)
		}
		n[i] = v
	}
	return Profile{Name: name, Width: n[0], FPS: n[1], Kbps: n[2]}, nil
}

// startFFmpegExec starts ffmpeg with os/exec: stdout is returned, stderr
// goes to stderr, and wait reaps it (stderr is complete after wait).
// Cancelling ctx kills it.
func startFFmpegExec(ctx context.Context, ffmpeg string, args []string, stderr io.Writer) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	hideWindow(cmd)
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	afterStart(cmd)
	return out, cmd.Wait, nil
}
