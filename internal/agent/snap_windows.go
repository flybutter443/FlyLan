//go:build windows

package agent

import (
	"errors"
	"fmt"
	"image"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procGetDeviceCaps          = gdi32.NewProc("GetDeviceCaps")
	procGetForegroundWindow    = user32.NewProc("GetForegroundWindow")
)

const (
	capHorzRes = 8
	capVertRes = 10
	srccopy    = 0x00CC0020
)

// grabRawSnap captures the primary monitor via Win32 GDI on the input desktop
// thread (so lock screen / UAC work under the service), then converts BGRA to
// RGBA off the input thread.
func grabRawSnap() (*rawSnap, error) {
	var (
		bgra     []byte
		w, h     int
		desktop  string
		winTitle string
		capErr   error
	)
	onDesk(func() {
		desktop = inputDesktop()
		winTitle = foregroundWindowTitle()
		bgra, w, h, capErr = grabDesktopBGRA()
	})
	if capErr != nil {
		return nil, capErr
	}
	if w <= 0 || h <= 0 || len(bgra) < w*h*4 {
		return nil, errors.New("empty screen capture")
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	n := w * h * 4
	for i := 0; i < n; i += 4 {
		pix[i+0] = bgra[i+2] // R
		pix[i+1] = bgra[i+1] // G
		pix[i+2] = bgra[i+0] // B
		pix[i+3] = 0xff      // A
	}
	return &rawSnap{img: img, desktop: desktop, window: winTitle}, nil
}

func foregroundWindowTitle() string {
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return ""
	}
	buf := make([]uint16, 256)
	n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(buf[:n]))
}

func grabDesktopBGRA() ([]byte, int, int, error) {
	hdcScreen, _, err := procGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, 0, 0, fmt.Errorf("GetDC: %v", err)
	}
	defer procReleaseDC.Call(0, hdcScreen)

	wCap, _, _ := procGetDeviceCaps.Call(hdcScreen, capHorzRes)
	hCap, _, _ := procGetDeviceCaps.Call(hdcScreen, capVertRes)
	w, h := int(wCap), int(hCap)
	if w <= 0 || h <= 0 {
		sw, _, _ := procGetSystemMetrics.Call(0)
		sh, _, _ := procGetSystemMetrics.Call(1)
		w, h = int(sw), int(sh)
	}
	if w <= 0 || h <= 0 {
		return nil, 0, 0, errors.New("screen size is 0")
	}

	hdcMem, _, err := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleDC: %v", err)
	}
	defer procDeleteDC.Call(hdcMem)

	hBmp, _, err := procCreateCompatibleBitmap.Call(hdcScreen, uintptr(w), uintptr(h))
	if hBmp == 0 {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleBitmap: %v", err)
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(hdcMem, hBmp)
	defer procSelectObject.Call(hdcMem, oldObj)

	if r, _, err := procBitBlt.Call(hdcMem, 0, 0, uintptr(w), uintptr(h), hdcScreen, 0, 0, srccopy); r == 0 {
		return nil, 0, 0, fmt.Errorf("BitBlt: %v", err)
	}

	bi := bitmapInfoW{
		size:     40,
		width:    int32(w),
		height:   -int32(h), // top-down DIB
		planes:   1,
		bitCount: 32,
	}
	buf := make([]byte, w*h*4)
	r, _, err := procGetDIBits.Call(hdcMem, hBmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), 0)
	if r == 0 {
		return nil, 0, 0, fmt.Errorf("GetDIBits: %v", err)
	}
	return buf, w, h, nil
}
