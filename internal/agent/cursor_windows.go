//go:build windows

package agent

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	gdi32             = windows.NewLazySystemDLL("gdi32.dll")
	procGetCursorInfo = user32.NewProc("GetCursorInfo")
	procGetIconInfo   = user32.NewProc("GetIconInfo")
	procGetDC         = user32.NewProc("GetDC")
	procReleaseDC     = user32.NewProc("ReleaseDC")
	procGetObject     = gdi32.NewProc("GetObjectW")
	procGetDIBits     = gdi32.NewProc("GetDIBits")
	procDeleteObject  = gdi32.NewProc("DeleteObject")
)

type cursorInfoW struct {
	size   uint32
	flags  uint32
	cursor uintptr
	x, y   int32
}

type iconInfoW struct {
	isIcon   int32
	hotX     uint32
	hotY     uint32
	_        uint32
	hbmMask  uintptr
	hbmColor uintptr
}

type bitmapW struct {
	typ        int32
	width      int32
	height     int32
	widthBytes int32
	planes     uint16
	bitsPixel  uint16
	_          uint32
	bits       uintptr
}

type bitmapInfoW struct {
	size        uint32
	width       int32
	height      int32
	planes      uint16
	bitCount    uint16
	compression uint32
	sizeImage   uint32
	xPels       int32
	yPels       int32
	clrUsed     uint32
	clrImp      uint32
	colors      [256]uint32
}

const cursorShowing = 0x1

// currentCursor reads the pointer on the input desktop (see onDesk).
// Only the Win32 icon/DIB calls run on deskWorker; PNG encoding runs on
// the caller's goroutine so SendInput is never delayed.
func currentCursor() (key string, hidden bool, read func() *cursorShape) {
	var h uintptr
	onDesk(func() { key, hidden, h = cursorNow() })
	if h != 0 {
		read = func() *cursorShape {
			var raw *rawCursor
			onDesk(func() { raw = captureCursor(h) })
			if raw == nil {
				return nil
			}
			return encodeCursor(raw)
		}
	}
	return key, hidden, read
}

func cursorNow() (string, bool, uintptr) {
	ci := cursorInfoW{size: uint32(unsafe.Sizeof(cursorInfoW{}))}
	if r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return "", false, 0
	}
	if ci.flags&cursorShowing == 0 || ci.cursor == 0 {
		return "", true, 0
	}
	h := ci.cursor
	return strconv.FormatUint(uint64(h), 16), false, h
}

type rawCursor struct {
	w, h2    int
	hotX     int
	hotY     int
	mask     []byte
	col      []byte
	hasColor bool
}

func captureCursor(h uintptr) *rawCursor {
	var ii iconInfoW
	if r, _, _ := procGetIconInfo.Call(h, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return nil
	}
	if ii.hbmMask != 0 {
		defer procDeleteObject.Call(ii.hbmMask)
	}
	if ii.hbmColor != 0 {
		defer procDeleteObject.Call(ii.hbmColor)
	}
	if ii.hbmMask == 0 {
		return nil
	}
	hdc, _, _ := procGetDC.Call(0)
	if hdc == 0 {
		return nil
	}
	defer procReleaseDC.Call(0, hdc)

	w, mh := bitmapSize(ii.hbmMask)
	if w <= 0 || mh <= 0 || w > 256 || mh > 512 {
		return nil
	}
	h2 := mh
	if ii.hbmColor == 0 {
		h2 = mh / 2
	}
	mask := dib(hdc, ii.hbmMask, w, mh)
	if mask == nil {
		return nil
	}
	var col []byte
	if ii.hbmColor != 0 {
		col = dib(hdc, ii.hbmColor, w, h2)
		if col == nil {
			return nil
		}
	}
	return &rawCursor{
		w: w, h2: h2, hotX: int(ii.hotX), hotY: int(ii.hotY),
		mask: mask, col: col, hasColor: ii.hbmColor != 0,
	}
}

// dib reads a bitmap as 32-bit top-down BGRA rows.
func dib(hdc, hbm uintptr, w, h int) []byte {
	bi := bitmapInfoW{width: int32(w), height: -int32(h), planes: 1, bitCount: 32}
	bi.size = 40
	buf := make([]byte, w*h*4)
	r, _, _ := procGetDIBits.Call(hdc, hbm, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), 0)
	if r == 0 {
		return nil
	}
	return buf
}

func bitmapSize(hbm uintptr) (int, int) {
	var bm bitmapW
	if r, _, _ := procGetObject.Call(hbm, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm))); r == 0 {
		return 0, 0
	}
	return int(bm.width), int(bm.height)
}

func readCursor(h uintptr) *cursorShape {
	raw := captureCursor(h)
	if raw == nil {
		return nil
	}
	return encodeCursor(raw)
}

// encodeCursor turns captured cursor pixels into a PNG. Colour cursors use
// their alpha (or the AND mask when they have none); monochrome cursors are
// AND and XOR masks stacked, where "invert" pixels (the I-beam) become black
// with a white outline so they show on any background.
func encodeCursor(rc *rawCursor) *cursorShape {
	w, h2, mask, col := rc.w, rc.h2, rc.mask, rc.col
	img := image.NewNRGBA(image.Rect(0, 0, w, h2))
	invert := make([]bool, w*h2)
	if rc.hasColor {
		hasAlpha := false
		for i := 3; i < len(col); i += 4 {
			if col[i] != 0 {
				hasAlpha = true
				break
			}
		}
		for i := 0; i < w*h2; i++ {
			b, g, r, a := col[i*4], col[i*4+1], col[i*4+2], col[i*4+3]
			and := mask[i*4] != 0
			if !hasAlpha {
				switch {
				case !and:
					a = 255
				case r|g|b != 0: // AND 1 + colour = invert
					invert[i] = true
					r, g, b, a = 0, 0, 0, 255
				default:
					a = 0
				}
			}
			img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = r, g, b, a
		}
	} else {
		for i := 0; i < w*h2; i++ {
			and := mask[i*4] != 0
			xor := mask[(i+w*h2)*4] != 0
			var c color.NRGBA
			switch {
			case !and && !xor:
				c = color.NRGBA{A: 255}
			case !and && xor:
				c = color.NRGBA{255, 255, 255, 255}
			case and && xor:
				invert[i] = true
				c = color.NRGBA{A: 255}
			}
			img.SetNRGBA(i%w, i/w, c)
		}
	}
	// White outline around inverted pixels.
	for y := 0; y < h2; y++ {
		for x := 0; x < w; x++ {
			if !invert[y*w+x] {
				continue
			}
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					nx, ny := x+dx, y+dy
					if nx < 0 || ny < 0 || nx >= w || ny >= h2 {
						continue
					}
					if img.NRGBAAt(nx, ny).A == 0 {
						img.SetNRGBA(nx, ny, color.NRGBA{255, 255, 255, 255})
					}
				}
			}
		}
	}
	visible := false
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0 {
			visible = true
			break
		}
	}
	if !visible { // a fully transparent result would be an invisible cursor
		return nil
	}
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil {
		return nil
	}
	return &cursorShape{png: buf.Bytes(), x: rc.hotX, y: rc.hotY}
}
