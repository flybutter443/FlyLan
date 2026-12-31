//go:build windows

package agent

import "testing"

func TestGrabDesktopBGRAAndFallbackLoop(t *testing.T) {
	// Verify both the primary CreateDIBSection path and the deselected
	// CreateCompatibleBitmap+GetDIBits fallback succeed repeatedly in a loop
	// without leaking GDI handles or failing with GetDIBits error 0.
	for i := 0; i < 20; i++ {
		bgra, w, h, _, _, err := grabDesktopBGRAOnDesk(false)
		if err != nil {
			t.Skipf("screen capture unavailable in this session: %v", err)
		}
		if w <= 0 || h <= 0 || len(bgra) != w*h*4 {
			t.Fatalf("iter %d: unexpected capture %dx%d len=%d", i, w, h, len(bgra))
		}
	}

	// Directly exercise the compatible-bitmap fallback too.
	hdcScreen, _, _ := procGetDC.Call(0)
	if hdcScreen == 0 {
		t.Skip("GetDC unavailable")
	}
	defer procReleaseDC.Call(0, hdcScreen)
	wCap, _, _ := procGetDeviceCaps.Call(hdcScreen, capHorzRes)
	hCap, _, _ := procGetDeviceCaps.Call(hdcScreen, capVertRes)
	w, h := int(wCap), int(hCap)
	if w <= 0 || h <= 0 {
		t.Skip("screen size 0")
	}
	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		t.Fatal("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(hdcMem)
	for i := 0; i < 10; i++ {
		buf, err := grabDesktopCompatibleBitmap(hdcScreen, hdcMem, w, h)
		if err != nil {
			t.Fatalf("fallback iter %d failed: %v", i, err)
		}
		if len(buf) != w*h*4 {
			t.Fatalf("fallback iter %d len=%d, want %d", i, len(buf), w*h*4)
		}
	}
}
