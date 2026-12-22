package agent

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func TestResizeRGBA(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	for y := 0; y < 1080; y++ {
		for x := 0; x < 1920; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 12, G: 180, B: 90, A: 255})
		}
	}
	dst := resizeRGBA(src, 960)
	if dst.Bounds().Dx() != 960 || dst.Bounds().Dy() != 540 {
		t.Fatalf("resized to %dx%d, want 960x540", dst.Bounds().Dx(), dst.Bounds().Dy())
	}
	r, g, b, _ := dst.At(480, 270).RGBA()
	if r>>8 != 12 || g>>8 != 180 || b>>8 != 90 {
		t.Fatalf("pixel mismatch: got (%d,%d,%d)", r>>8, g>>8, b>>8)
	}
	// Never upscales.
	same := resizeRGBA(dst, 1920)
	if same != dst {
		t.Fatal("expected no-op when src width <= maxW")
	}
}

func TestClampSnapParams(t *testing.T) {
	w, q := clampSnapParams(nil)
	if w != defaultSnapWidth || q != defaultSnapQuality {
		t.Fatalf("defaults = (%d,%d)", w, q)
	}
	w, q = clampSnapParams(&proto.Snap{Width: 10, Quality: 200})
	if w != minSnapWidth || q != maxSnapQuality {
		t.Fatalf("clamped = (%d,%d)", w, q)
	}
}

func TestCaptureSnap(t *testing.T) {
	snap, err := captureSnap(640, 70)
	if err != nil {
		t.Skipf("screen capture unavailable in this session: %v", err)
	}
	if snap.Width <= 0 || snap.Width > 640 || snap.Height <= 0 {
		t.Fatalf("unexpected dimensions %dx%d", snap.Width, snap.Height)
	}
	raw, err := base64.StdEncoding.DecodeString(snap.JPEG)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	if img.Bounds().Dx() != snap.Width || img.Bounds().Dy() != snap.Height {
		t.Fatalf("jpeg bounds %v != %dx%d", img.Bounds(), snap.Width, snap.Height)
	}
}
