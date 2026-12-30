//go:build windows

package agent

import (
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"
)

// Windows DXGI allows only ONE IDXGIOutputDuplication per output inside a
// single process (a second DuplicateOutput returns E_INVALIDARG). nativeHub
// therefore owns a single shared D3D11 device, IMFDXGIDeviceManager, and
// IDXGIOutputDuplication on a dedicated desktop-attached OS thread, serving
// all active streams (low, high, ctl, WAN) simultaneously from one capture.
type nativeHub struct {
	calls chan func()
	stop  chan struct{}
	done  chan struct{}

	// Immutable after init succeeds; safe to read by encoders.
	dev         *comObject
	dxgiMgr     *comObject
	vdev        *comObject
	vendorID    uint32
	adapterLUID uint64

	// Owned exclusively by the hub OS thread.
	ctx          *comObject
	vctx         *comObject
	dupl         *comObject
	bgraClean    *comObject
	bgraMouse    *comObject
	bgraMouseSrf *comObject
	originX      int32
	originY      int32
	srcW, srcH   int
	surfGen      uint64
	hasFrame     bool
	deskSeq      uint64
	mouseSeq     uint64
	lastCur      cursorInfoW
	desktopH     uintptr
	lastReopen   time.Time
}

var errNativeAccessLost = errors.New("dxgi desktop duplication access lost")

func startNativeHub(logf func(string, ...any)) (*nativeHub, error) {
	if err := mfAcquire(); err != nil {
		return nil, err
	}
	h := &nativeHub{
		calls: make(chan func(), 16),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	ready := make(chan error, 1)
	go h.loop(ready, logf)
	if err := <-ready; err != nil {
		<-h.done
		mfRelease()
		return nil, err
	}
	return h, nil
}

func (h *nativeHub) Close() {
	select {
	case <-h.stop:
		return
	default:
		close(h.stop)
	}
	<-h.done
	mfRelease()
}

func (h *nativeHub) call(fn func() error) error {
	errc := make(chan error, 1)
	select {
	case <-h.stop:
		return errors.New("native hub closed")
	case h.calls <- func() { errc <- fn() }:
	}
	select {
	case <-h.stop:
		return errors.New("native hub closed")
	case err := <-errc:
		return err
	}
}

func (h *nativeHub) loop(ready chan<- error, logf func(string, ...any)) {
	runtime.LockOSThread()
	// Under the Windows service this thread binds to a desktop and creates
	// D3D11/DXGI objects; omitting UnlockOSThread lets the Go runtime
	// terminate the OS thread cleanly on exit instead of recycling a thread
	// tied to an old desktop.
	if !serviceChild {
		defer runtime.UnlockOSThread()
	}
	defer close(h.done)

	procCoInitializeEx.Call(0, coinitMultithreaded)
	defer procCoUninitialize.Call()

	procTimeBeginPeriod.Call(1)
	defer procTimeEndPeriod.Call(1)

	if err := h.init(logf); err != nil {
		h.teardown()
		ready <- err
		return
	}
	ready <- nil
	defer h.teardown()

	for {
		select {
		case <-h.stop:
			return
		case fn := <-h.calls:
			fn()
		}
	}
}

func (h *nativeHub) init(logf func(string, ...any)) error {
	// Under the Windows service, bind this thread to the active input desktop
	// BEFORE touching D3D11/DXGI so lock screens and UAC prompts can be captured.
	if serviceChild {
		dh, err := openInputDesktopForInput()
		if dh == 0 {
			return fmt.Errorf("OpenInputDesktop: %v", err)
		}
		if r, _, serr := procSetThreadDesktop.Call(dh); r == 0 {
			procCloseDesktop.Call(dh)
			return fmt.Errorf("SetThreadDesktop: %v", serr)
		}
		h.desktopH = dh
	}

	fls := []uint32{0xb100, 0xb000} // D3D_FEATURE_LEVEL_11_1, 11_0
	var fl uint32
	hr, _, _ := procD3D11CreateDevice.Call(
		0, d3dDriverTypeHardware, 0,
		d3d11CreateDeviceBGRA|d3d11CreateDeviceVideo,
		uintptr(unsafe.Pointer(&fls[0])), uintptr(len(fls)),
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&h.dev)),
		uintptr(unsafe.Pointer(&fl)),
		uintptr(unsafe.Pointer(&h.ctx)),
	)
	if int32(hr) < 0 {
		return hrErr("D3D11CreateDevice", int32(hr))
	}

	mt, hr32 := comQI(h.dev, &iidID3D10Multithread)
	if hr32 < 0 {
		return hrErr("QI ID3D10Multithread", hr32)
	}
	comCall(mt, 5, 1) // SetMultithreadProtected(TRUE)
	comRelease(mt)

	h.vdev, hr32 = comQI(h.dev, &iidID3D11VideoDevice)
	if hr32 < 0 {
		return hrErr("QI ID3D11VideoDevice", hr32)
	}
	h.vctx, hr32 = comQI(h.ctx, &iidID3D11VideoContext)
	if hr32 < 0 {
		return hrErr("QI ID3D11VideoContext", hr32)
	}

	var resetToken uint32
	hr, _, _ = procMFCreateDXGIDeviceMgr.Call(uintptr(unsafe.Pointer(&resetToken)), uintptr(unsafe.Pointer(&h.dxgiMgr)))
	if int32(hr) < 0 {
		return hrErr("MFCreateDXGIDeviceManager", int32(hr))
	}
	if r := int32(comCall(h.dxgiMgr, 7, comAddr(h.dev), uintptr(resetToken))); r < 0 {
		return hrErr("IMFDXGIDeviceManager.ResetDevice", r)
	}

	if err := h.openDuplication(); err != nil {
		return err
	}
	// Grab an initial frame (short wait) so frame 0 is never blank black.
	_ = h.pollDesktopLocked(150)
	if logf != nil {
		logf("native capture hub ready: %dx%d (vendor 0x%04x, fl 0x%x)", h.srcW, h.srcH, h.vendorID, fl)
	}
	return nil
}

func (h *nativeHub) openDuplication() error {
	comRelease(h.dupl)
	h.dupl = nil

	dxgiDev, hr32 := comQI(h.dev, &iidIDXGIDevice)
	if hr32 < 0 {
		return hrErr("QI IDXGIDevice", hr32)
	}
	defer comRelease(dxgiDev)

	var adapter *comObject
	if r := int32(comCall(dxgiDev, 7, uintptr(unsafe.Pointer(&adapter)))); r < 0 {
		return hrErr("IDXGIDevice.GetAdapter", r)
	}
	defer comRelease(adapter)

	var adesc dxgiAdapterDesc
	if r := int32(comCall(adapter, 8, uintptr(unsafe.Pointer(&adesc)))); r >= 0 {
		h.vendorID = adesc.VendorId
		h.adapterLUID = adesc.AdapterLuid
	}

	var out0 *comObject
	if r := int32(comCall(adapter, 7, 0, uintptr(unsafe.Pointer(&out0)))); r < 0 {
		return hrErr("IDXGIAdapter.EnumOutputs(0)", r)
	}
	defer comRelease(out0)

	var odesc dxgiOutputDesc
	if r := int32(comCall(out0, 7, uintptr(unsafe.Pointer(&odesc)))); r >= 0 {
		h.originX, h.originY = odesc.Left, odesc.Top
		w := int(odesc.Right - odesc.Left)
		ht := int(odesc.Bottom - odesc.Top)
		if w > 0 && ht > 0 {
			if err := h.ensureSurfacesLocked(w, ht); err != nil {
				return err
			}
		}
	}

	out1, hr32 := comQI(out0, &iidIDXGIOutput1)
	if hr32 < 0 {
		return hrErr("QI IDXGIOutput1", hr32)
	}
	defer comRelease(out1)

	if r := int32(comCall(out1, 22, comAddr(h.dev), uintptr(unsafe.Pointer(&h.dupl)))); r < 0 {
		return hrErr("IDXGIOutput1.DuplicateOutput", r)
	}
	h.hasFrame = false
	return nil
}

func (h *nativeHub) ensureSurfacesLocked(w, ht int) error {
	if w == h.srcW && ht == h.srcH && h.bgraClean != nil {
		return nil
	}
	comRelease(h.bgraMouseSrf)
	comRelease(h.bgraMouse)
	comRelease(h.bgraClean)
	h.bgraMouseSrf, h.bgraMouse, h.bgraClean = nil, nil, nil

	desc := d3d11Tex2DDesc{
		Width: uint32(w), Height: uint32(ht), MipLevels: 1, ArraySize: 1,
		Format: dxgiFormatBGRA8, SampleCount: 1,
		BindFlags: d3d11BindRenderTarget | d3d11BindShaderResource,
	}
	if r := int32(comCall(h.dev, 5, uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&h.bgraClean)))); r < 0 {
		return hrErr("CreateTexture2D bgraClean", r)
	}
	mouseDesc := desc
	mouseDesc.Misc = d3d11ResourceMiscGDICompatible
	if r := int32(comCall(h.dev, 5, uintptr(unsafe.Pointer(&mouseDesc)), 0, uintptr(unsafe.Pointer(&h.bgraMouse)))); r < 0 {
		h.bgraMouse = nil
	} else {
		var hr32 int32
		h.bgraMouseSrf, hr32 = comQI(h.bgraMouse, &iidIDXGISurface1)
		if hr32 < 0 {
			comRelease(h.bgraMouse)
			h.bgraMouse, h.bgraMouseSrf = nil, nil
		}
	}
	h.srcW, h.srcH = w, ht
	h.surfGen++
	h.deskSeq++
	h.mouseSeq = 0
	return nil
}

func (h *nativeHub) pollDesktopLocked(timeoutMs uint32) error {
	if h.dupl == nil {
		if err := h.openDuplication(); err != nil {
			return err
		}
	}
	var fi dxgiFrameInfo
	var dr *comObject
	r := int32(comCall(h.dupl, 8, uintptr(timeoutMs), uintptr(unsafe.Pointer(&fi)), uintptr(unsafe.Pointer(&dr))))
	switch r {
	case 0:
		tex, hr32 := comQI(dr, &iidID3D11Texture2D)
		comRelease(dr)
		if hr32 >= 0 {
			var td d3d11Tex2DDesc
			comCall(tex, 10, uintptr(unsafe.Pointer(&td)))
			if int(td.Width) != h.srcW || int(td.Height) != h.srcH {
				_ = h.ensureSurfacesLocked(int(td.Width), int(td.Height))
			}
			if h.bgraClean != nil {
				comCall(h.ctx, 47, comAddr(h.bgraClean), comAddr(tex)) // CopyResource
				h.deskSeq++
				h.hasFrame = true
			}
			comRelease(tex)
		}
		comCall(h.dupl, 14) // ReleaseFrame
		return nil
	case dxgiErrWaitTimeout:
		return nil
	case dxgiErrAccessLost:
		if time.Since(h.lastReopen) < 250*time.Millisecond {
			return errNativeAccessLost
		}
		h.lastReopen = time.Now()
		if err := h.openDuplication(); err != nil {
			return errNativeAccessLost
		}
		return nil
	case dxgiErrDeviceRemoved, dxgiErrDeviceReset:
		return hrErr("AcquireNextFrame device lost", r)
	default:
		return hrErr("AcquireNextFrame", r)
	}
}

func (h *nativeHub) teardown() {
	comRelease(h.bgraMouseSrf)
	comRelease(h.bgraMouse)
	comRelease(h.bgraClean)
	comRelease(h.dupl)
	comRelease(h.dxgiMgr)
	comRelease(h.vctx)
	comRelease(h.vdev)
	comRelease(h.ctx)
	comRelease(h.dev)
	if h.desktopH != 0 {
		procCloseDesktop.Call(h.desktopH)
		h.desktopH = 0
	}
}

type hubSurfaceInfo struct {
	srcW, srcH int
	surfGen    uint64
	bgraClean  *comObject
	bgraMouse  *comObject
}

func (h *nativeHub) surfaceInfo() (hubSurfaceInfo, error) {
	var out hubSurfaceInfo
	err := h.call(func() error {
		out = hubSurfaceInfo{
			srcW: h.srcW, srcH: h.srcH, surfGen: h.surfGen,
			bgraClean: h.bgraClean, bgraMouse: h.bgraMouse,
		}
		return nil
	})
	return out, err
}

// captureAndBlt captures the latest desktop texture (non-blocking), optionally
// composites the hardware cursor onto bgraMouse without dirtying bgraClean,
// and executes D3D11 VideoProcessorBlt into outView (NV12 VRAM texture).
func (h *nativeHub) captureAndBlt(drawMouse bool, expectedSurfGen uint64, vp, inViewClean, inViewMouse, outView *comObject) (surfaceChanged bool, err error) {
	err = h.call(func() error {
		waitMs := uint32(0)
		if !h.hasFrame {
			waitMs = 16
		}
		if err := h.pollDesktopLocked(waitMs); err != nil {
			return err
		}
		if h.surfGen != expectedSurfGen {
			surfaceChanged = true
			return nil
		}
		inView := inViewClean
		if drawMouse && h.bgraMouseSrf != nil && inViewMouse != nil {
			ci := cursorInfoW{size: uint32(unsafe.Sizeof(cursorInfoW{}))}
			procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci)))
			if h.mouseSeq != h.deskSeq || ci != h.lastCur {
				comCall(h.ctx, 47, comAddr(h.bgraMouse), comAddr(h.bgraClean)) // GPU copy clean -> mouse scratch
				drawCursorOnDXGISurface(h.bgraMouseSrf, ci, h.originX, h.originY)
				h.mouseSeq = h.deskSeq
				h.lastCur = ci
			}
			inView = inViewMouse
		}
		stream := d3d11VPStream{Enable: 1, pInput: comAddr(inView)}
		if r := int32(comCall(h.vctx, 53, comAddr(vp), comAddr(outView), 0, 1, uintptr(unsafe.Pointer(&stream)))); r < 0 {
			return hrErr("VideoProcessorBlt", r)
		}
		return nil
	})
	return surfaceChanged, err
}

// Agent-level reference-counted hub lifecycle so idle agents keep 0 MB VRAM.
func (a *Agent) acquireNativeHub() (*nativeHub, error) {
	a.nativeMu.Lock()
	defer a.nativeMu.Unlock()
	if a.native == nil {
		h, err := startNativeHub(a.logf)
		if err != nil {
			return nil, err
		}
		a.native = h
	}
	a.nativeRefs++
	return a.native, nil
}

func (a *Agent) releaseNativeHub(h *nativeHub) {
	if h == nil {
		return
	}
	var toClose *nativeHub
	a.nativeMu.Lock()
	if a.native == h {
		a.nativeRefs--
		if a.nativeRefs <= 0 {
			toClose = a.native
			a.native = nil
			a.nativeRefs = 0
		}
	}
	a.nativeMu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

func (a *Agent) closeNative() {
	a.nativeMu.Lock()
	toClose := a.native
	a.native = nil
	a.nativeRefs = 0
	a.nativeMu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}
