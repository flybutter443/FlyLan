package agent

import (
	"runtime"
	"strings"
	"testing"
)

func filterComplexArg(t *testing.T, args []string) string {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-filter_complex" {
			return args[i+1]
		}
	}
	t.Fatalf("no -filter_complex in args: %v", args)
	return ""
}

func TestBuildArgsGPUZeroCopy(t *testing.T) {
	p := Profile{Name: "high", Width: 1920, FPS: 60, Kbps: 8000, NoMouse: true}
	for _, enc := range []string{"h264_nvenc", "h264_amf", "h264_mf"} {
		args := BuildArgs("ddagrab_gpu", enc, p)
		fc := filterComplexArg(t, args)
		if !strings.Contains(fc, "ddagrab=output_idx=0:draw_mouse=0:framerate=60,") {
			t.Errorf("%s: missing ddagrab source in %q", enc, fc)
		}
		wantScale := "scale_d3d11=width='trunc(min(1920,iw)/2)*2':height='trunc(ih*min(1920,iw)/iw/2)*2':format=nv12[v]"
		if !strings.HasSuffix(fc, wantScale) {
			t.Errorf("%s: filter_complex = %q, want suffix %q", enc, fc, wantScale)
		}
		if strings.Contains(fc, "hwdownload") {
			t.Errorf("%s: zero-copy pipeline must not contain hwdownload: %q", enc, fc)
		}
		if strings.Contains(fc, ",scale=") {
			t.Errorf("%s: zero-copy pipeline must not use CPU swscale: %q", enc, fc)
		}
	}
}

func TestBuildArgsGPULibx264AndFallbacks(t *testing.T) {
	low := Profile{Name: "low", Width: 960, FPS: 30, Kbps: 2000}

	// libx264 with ddagrab_gpu: GPU scale+CSC to NV12, then compact NV12 download.
	x264FC := filterComplexArg(t, BuildArgs("ddagrab_gpu", "libx264", low))
	wantX264 := "ddagrab=output_idx=0:draw_mouse=1:framerate=30,scale_d3d11=width='trunc(min(960,iw)/2)*2':height='trunc(ih*min(960,iw)/iw/2)*2':format=nv12,hwdownload,format=nv12[v]"
	if x264FC != wantX264 {
		t.Fatalf("libx264 ddagrab_gpu = %q, want %q", x264FC, wantX264)
	}

	// Unsupported encoder with ddagrab_gpu defensively uses CPU download chain.
	qsvFC := filterComplexArg(t, BuildArgs("ddagrab_gpu", "h264_qsv", low))
	if !strings.Contains(qsvFC, "hwdownload,format=bgra,scale=") || !strings.Contains(qsvFC, ",format=nv12[v]") {
		t.Fatalf("h264_qsv ddagrab_gpu defensive fallback = %q", qsvFC)
	}

	// Classic ddagrab CPU fallback remains intact.
	cpuFC := filterComplexArg(t, BuildArgs("ddagrab", "h264_nvenc", low))
	if !strings.Contains(cpuFC, "hwdownload,format=bgra,scale=") || strings.Contains(cpuFC, "scale_d3d11") {
		t.Fatalf("classic ddagrab fallback = %q", cpuFC)
	}
}

func TestDefaultSourcesFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		for _, enc := range []string{"h264_nvenc", "h264_amf", "h264_mf", "libx264"} {
			got := defaultSourcesFor(enc)
			if strings.Join(got, ",") != "ddagrab_gpu,ddagrab,gdigrab" {
				t.Errorf("%s sources = %v", enc, got)
			}
		}
		if got := defaultSourcesFor("h264_qsv"); strings.Join(got, ",") != "ddagrab,gdigrab" {
			t.Errorf("h264_qsv sources = %v", got)
		}
	} else {
		if got := defaultSourcesFor("h264_nvenc"); strings.Join(got, ",") != "test" {
			t.Errorf("non-windows sources = %v", got)
		}
	}
}
