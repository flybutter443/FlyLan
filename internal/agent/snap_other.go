//go:build !windows

package agent

import (
	"image"
	"image/color"
)

// grabRawSnap returns a deterministic synthetic test picture on non-Windows
// development machines without a desktop.
func grabRawSnap() (*rawSnap, error) {
	const w, h = 960, 540
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 24, G: 32, B: 48, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	// Three colour bars so colour/template rules can be tested without Windows.
	bars := []struct {
		x0, x1 int
		c      color.RGBA
	}{
		{40, 280, color.RGBA{R: 16, G: 185, B: 129, A: 255}},
		{340, 620, color.RGBA{R: 59, G: 130, B: 246, A: 255}},
		{680, 920, color.RGBA{R: 245, G: 158, B: 11, A: 255}},
	}
	for _, b := range bars {
		for y := 80; y < 220; y++ {
			for x := b.x0; x < b.x1; x++ {
				img.SetRGBA(x, y, b.c)
			}
		}
	}
	return &rawSnap{img: img, desktop: "Test", window: "FlyLan Test"}, nil
}
