package agent

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"

	"github.com/flybutter443/FlyLan/internal/proto"
)

const (
	defaultSnapWidth   = 960
	minSnapWidth       = 160
	maxSnapWidth       = 1920
	defaultSnapQuality = 75
	minSnapQuality     = 30
	maxSnapQuality     = 95
)

type rawSnap struct {
	img     *image.RGBA
	desktop string
	window  string
}

func clampSnapParams(req *proto.Snap) (maxW, quality int) {
	maxW, quality = defaultSnapWidth, defaultSnapQuality
	if req != nil {
		if req.Width > 0 {
			maxW = req.Width
		}
		if req.Quality > 0 {
			quality = req.Quality
		}
	}
	if maxW < minSnapWidth {
		maxW = minSnapWidth
	} else if maxW > maxSnapWidth {
		maxW = maxSnapWidth
	}
	if quality < minSnapQuality {
		quality = minSnapQuality
	} else if quality > maxSnapQuality {
		quality = maxSnapQuality
	}
	return maxW, quality
}

func (a *Agent) handleSnap(session string, req *proto.Snap) {
	a.snapMu.Lock()
	defer a.snapMu.Unlock()

	maxW, quality := clampSnapParams(req)
	snap, err := captureSnap(maxW, quality)
	if err != nil {
		a.post(proto.Message{Type: proto.TypeSnap, Session: session, Error: err.Error()})
		return
	}
	a.post(proto.Message{Type: proto.TypeSnap, Session: session, Snap: snap})
}

func captureSnap(maxW, quality int) (*proto.Snap, error) {
	raw, err := grabRawSnap()
	if err != nil {
		return nil, err
	}
	img := resizeRGBA(raw.img, maxW)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	b := img.Bounds()
	return &proto.Snap{
		Width:   b.Dx(),
		Height:  b.Dy(),
		Quality: quality,
		JPEG:    base64.StdEncoding.EncodeToString(buf.Bytes()),
		Desktop: raw.desktop,
		Window:  raw.window,
	}, nil
}

// resizeRGBA downscales src using fast bilinear sampling when its width
// exceeds maxW. It never upscales.
func resizeRGBA(src *image.RGBA, maxW int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 || sw <= maxW {
		return src
	}
	dw := maxW
	dh := max(1, (sh*dw+sw/2)/sw)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))

	xScale := float64(sw) / float64(dw)
	yScale := float64(sh) / float64(dh)
	for dy := 0; dy < dh; dy++ {
		sy := (float64(dy)+0.5)*yScale - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := min(y0+1, sh-1)
		fy := sy - float64(y0)
		wy0 := 1 - fy
		row0 := (sb.Min.Y + y0 - sb.Min.Y) * src.Stride
		row1 := (sb.Min.Y + y1 - sb.Min.Y) * src.Stride
		dRow := dy * dst.Stride
		for dx := 0; dx < dw; dx++ {
			sx := (float64(dx)+0.5)*xScale - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := min(x0+1, sw-1)
			fx := sx - float64(x0)
			wx0 := 1 - fx

			i00 := row0 + x0*4
			i10 := row0 + x1*4
			i01 := row1 + x0*4
			i11 := row1 + x1*4

			w00 := wx0 * wy0
			w10 := fx * wy0
			w01 := wx0 * fy
			w11 := fx * fy

			di := dRow + dx*4
			dst.Pix[di+0] = uint8(float64(src.Pix[i00+0])*w00 + float64(src.Pix[i10+0])*w10 + float64(src.Pix[i01+0])*w01 + float64(src.Pix[i11+0])*w11 + 0.5)
			dst.Pix[di+1] = uint8(float64(src.Pix[i00+1])*w00 + float64(src.Pix[i10+1])*w10 + float64(src.Pix[i01+1])*w01 + float64(src.Pix[i11+1])*w11 + 0.5)
			dst.Pix[di+2] = uint8(float64(src.Pix[i00+2])*w00 + float64(src.Pix[i10+2])*w10 + float64(src.Pix[i01+2])*w01 + float64(src.Pix[i11+2])*w11 + 0.5)
			dst.Pix[di+3] = 0xff
		}
	}
	return dst
}
