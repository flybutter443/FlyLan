//go:build !windows

package agent

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// minimalFLV returns a valid FLV stream carrying one AVC sequence header
// (baseline SPS/PPS) and one IDR keyframe, matching what NewFLVReader expects.
func minimalFLV() []byte {
	// Minimal Baseline profile SPS (64x64) and PPS NAL units.
	sps := []byte{0x67, 0x42, 0x00, 0x0a, 0xf8, 0x41, 0xa2}
	pps := []byte{0x68, 0xce, 0x38, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x10}

	var avcc bytes.Buffer
	avcc.Write([]byte{
		0x17, 0x00, 0x00, 0x00, 0x00, // keyframe + AVC + seq header + cts=0
		0x01, sps[1], sps[2], sps[3], 0xff, // AVCDecoderConfigurationRecord
		0xe1,
	})
	_ = binary.Write(&avcc, binary.BigEndian, uint16(len(sps)))
	avcc.Write(sps)
	avcc.WriteByte(0x01)
	_ = binary.Write(&avcc, binary.BigEndian, uint16(len(pps)))
	avcc.Write(pps)

	var frame bytes.Buffer
	frame.Write([]byte{0x17, 0x01, 0x00, 0x00, 0x00}) // keyframe + AVC + NALU + cts=0
	_ = binary.Write(&frame, binary.BigEndian, uint32(len(idr)))
	frame.Write(idr)

	var out bytes.Buffer
	out.Write([]byte{'F', 'L', 'V', 0x01, 0x01, 0x00, 0x00, 0x00, 0x09, 0x00, 0x00, 0x00, 0x00})
	writeTag := func(ts uint32, payload []byte) {
		n := len(payload)
		out.Write([]byte{
			0x09,
			byte(n >> 16), byte(n >> 8), byte(n),
			byte(ts >> 16), byte(ts >> 8), byte(ts), byte(ts >> 24),
			0, 0, 0,
		})
		out.Write(payload)
		_ = binary.Write(&out, binary.BigEndian, uint32(11+n))
	}
	writeTag(0, avcc.Bytes())
	writeTag(16, frame.Bytes())
	return out.Bytes()
}

// If ddagrab_gpu fails immediately (0 frames, e.g. hybrid-GPU adapter mismatch
// or driver without D3D11 VideoProcessor), Stream.run falls back to ddagrab and
// updates Agent.currentSource() as soon as the first frame arrives.
func TestStreamFallsBackFromGPUZeroCopy(t *testing.T) {
	dir := t.TempDir()
	flvPath := filepath.Join(dir, "sample.flv")
	if err := os.WriteFile(flvPath, minimalFLV(), 0o644); err != nil {
		t.Fatal(err)
	}
	ff := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *scale_d3d11*) echo 'D3D11 VideoProcessor unavailable' >&2; exit 1 ;;\n" +
		"esac\n" +
		"cat '" + flvPath + "'\n" +
		"exec sleep 5\n"
	if err := os.WriteFile(ff, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "flylan")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := ParseProfile("low", "960x30x2000")
	a := &Agent{
		ffmpeg:  ff,
		encoder: "h264_nvenc",
		sources: []string{"ddagrab_gpu", "ddagrab", "gdigrab"},
		logf:    t.Logf,
	}
	s := newStream(a, p)
	sub := &Sub{track: track}
	s.Switch(sub)
	defer func() {
		sub.Close()
		s.mu.Lock()
		stop := s.stop
		s.mu.Unlock()
		if stop != nil {
			stop()
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a.currentSource() == "ddagrab" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("currentSource() = %q, want automatic fallback to ddagrab", a.currentSource())
}
