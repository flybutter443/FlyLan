package agent

import (
	"bytes"
	"os/exec"
	"testing"
)

// TestFLVFromFFmpeg encodes a short clip with the real ffmpeg pipeline and
// checks every frame comes out, keyframes carry SPS/PPS, and the size is read.
func TestFLVFromFFmpeg(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	args := BuildArgs("test", "libx264", Profile{Name: "low", Width: 640, FPS: 30, Kbps: 800})
	// drop -re and stop after 45 frames
	var a []string
	for _, s := range args {
		if s != "-re" {
			a = append(a, s)
		}
	}
	a = append(a[:len(a)-1], "-frames:v", "45", "pipe:1")
	out, err := exec.Command(ff, a...).Output()
	if err != nil {
		t.Fatal(err)
	}
	r := NewFLVReader(bytes.NewReader(out))
	n, keys := 0, 0
	last := int64(-1)
	for {
		fr, err := r.Next()
		if err != nil {
			break
		}
		n++
		if fr.TS < last {
			t.Fatalf("timestamp went back: %d after %d", fr.TS, last)
		}
		last = fr.TS
		if fr.Key {
			keys++
			if fr.Data[4]&0x1f != 7 {
				t.Fatalf("keyframe %d does not start with SPS (nal %d)", n, fr.Data[4]&0x1f)
			}
		}
		if fr.Width != 640 || fr.Height != 360 {
			t.Fatalf("size %dx%d", fr.Width, fr.Height)
		}
	}
	if last < 1300 || last > 1600 { // 44 frames at 30 fps, stamped in real time
		t.Fatalf("last timestamp %d ms", last)
	}
	if n != 45 || keys != 2 {
		t.Fatalf("frames %d keys %d, want 45 and 2", n, keys)
	}
}
