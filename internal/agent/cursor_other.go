//go:build !windows

package agent

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// Off Windows there is no pointer; with fake input a fixed arrow-ish
// square stands in so the page side can be tested.
func currentCursor() (string, bool, func() *cursorShape) {
	if !inputSupported {
		return "", false, nil
	}
	return "fake", false, func() *cursorShape {
		img := image.NewNRGBA(image.Rect(0, 0, 12, 12))
		for y := 0; y < 12; y++ {
			for x := 0; x <= y; x++ {
				img.Set(x, y, color.NRGBA{A: 255})
			}
		}
		var b bytes.Buffer
		_ = png.Encode(&b, img)
		return &cursorShape{png: b.Bytes()}
	}
}
