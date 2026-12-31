//go:build windows

package agent

import (
	"errors"
	"fmt"
	"image"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	procGdiFlush               = gdi32.NewProc("GdiFlush")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procGetDeviceCaps          = gdi32.NewProc("GetDeviceCaps")
	procGetForegroundWindow    = user32.NewProc("GetForegroundWindow")
)

const (
	capHorzRes      = 8
	capVertRes      = 10
	srccopy         = 0x00CC0020
	maxSnapAttempts = 3
)

// grabRawSnap captures the primary monitor via Win32 GDI on the input desktop
// thread (so lock screen / UAC work under the service), then converts BGRA to
// RGBA off the input thread.
func grabRawSnap() (*rawSnap, error) {
	bgra, w, h, desktop, winTitle, err := grabDesktopBGRAOnDesk(true)
	if err != nil {
		return nil, err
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

// grabDesktopBGRAOnDesk captures the screen on the input desktop thread and
// retries briefly on transient Win32 GDI failures (for example during a
// desktop switch, UAC transition, or fullscreen mode change).
func grabDesktopBGRAOnDesk(withMeta bool) ([]byte, int, int, string, string, error) {
	var lastErr error
	for attempt := 0; attempt < maxSnapAttempts; attempt++ {
		var (
			bgra     []byte
			w, h     int
			desktop  string
			winTitle string
			capErr   error
		)
		onDesk(func() {
			if withMeta {
				desktop = inputDesktop()
				winTitle = foregroundWindowTitle()
			}
			bgra, w, h, capErr = grabDesktopBGRA()
		})
		if capErr == nil {
			return bgra, w, h, desktop, winTitle, nil
		}
		lastErr = capErr
		if attempt+1 < maxSnapAttempts {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return nil, 0, 0, "", "", lastErr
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

	// Primary path: CreateDIBSection writes directly into a 32-bit top-down
	// BGRA DIB without calling GetDIBits (faster and immune to GetDIBits
	// failures on selected or driver-backed bitmaps).
	if buf, ok, dibErr := grabDesktopDIBSection(hdcScreen, hdcMem, w, h); ok {
		return buf, w, h, nil
	} else if dibErr != nil {
		// Fall through to compatible-bitmap fallback; surface BitBlt/GetDIBits error if fallback also fails.
		if fb, fbErr := grabDesktopCompatibleBitmap(hdcScreen, hdcMem, w, h); fbErr == nil {
			return fb, w, h, nil
		} else {
			return nil, 0, 0, fmt.Errorf("%v (fallback %v)", dibErr, fbErr)
		}
	}
	buf, err := grabDesktopCompatibleBitmap(hdcScreen, hdcMem, w, h)
	if err != nil {
		return nil, 0, 0, err
	}
	return buf, w, h, nil
}

func grabDesktopDIBSection(hdcScreen, hdcMem uintptr, w, h int) ([]byte, bool, error) {
	bi := bitmapInfoW{
		size:     40,
		width:    int32(w),
		height:   -int32(h), // top-down DIB
		planes:   1,
		bitCount: 32,
	}
	var bits unsafe.Pointer
	hDib, _, _ := procCreateDIBSection.Call(hdcScreen, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hDib == 0 || bits == nil {
		if hDib != 0 {
			procDeleteObject.Call(hDib)
		}
		return nil, false, nil
	}
	defer procDeleteObject.Call(hDib)

	oldObj, _, selErr := procSelectObject.Call(hdcMem, hDib)
	if oldObj == 0 {
		return nil, false, fmt.Errorf("SelectObject(DIB): %v", selErr)
	}
	r, _, bltErr := procBitBlt.Call(hdcMem, 0, 0, uintptr(w), uintptr(h), hdcScreen, 0, 0, srccopy)
	_, _, _ = procGdiFlush.Call()
	procSelectObject.Call(hdcMem, oldObj)
	if r == 0 {
		return nil, false, fmt.Errorf("BitBlt(DIB): %v", bltErr)
	}
	n := w * h * 4
	buf := make([]byte, n)
	copy(buf, unsafe.Slice((*byte)(bits), n))
	return buf, true, nil
}

func grabDesktopCompatibleBitmap(hdcScreen, hdcMem uintptr, w, h int) ([]byte, error) {
	hBmp, _, err := procCreateCompatibleBitmap.Call(hdcScreen, uintptr(w), uintptr(h))
	if hBmp == 0 {
		return nil, fmt.Errorf("CreateCompatibleBitmap: %v", err)
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, selErr := procSelectObject.Call(hdcMem, hBmp)
	if oldObj == 0 {
		return nil, fmt.Errorf("SelectObject: %v", selErr)
	}
	r, _, bltErr := procBitBlt.Call(hdcMem, 0, 0, uintptr(w), uintptr(h), hdcScreen, 0, 0, srccopy)
	// MSDN: the bitmap must NOT be selected into a device context when GetDIBits is called.
	procSelectObject.Call(hdcMem, oldObj)
	if r == 0 {
		return nil, fmt.Errorf("BitBlt: %v", bltErr)
	}

	bi := bitmapInfoW{
		size:     40,
		width:    int32(w),
		height:   -int32(h), // top-down DIB
		planes:   1,
		bitCount: 32,
	}
	buf := make([]byte, w*h*4)
	r, _, err = procGetDIBits.Call(hdcScreen, hBmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), 0)
	if r == 0 {
		return nil, fmt.Errorf("GetDIBits: %v", err)
	}
	return buf, nil
}
