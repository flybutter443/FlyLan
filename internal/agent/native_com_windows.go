//go:build windows

package agent

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type comGUID = windows.GUID

// comObject models the standard Windows COM interface header (pointer to a
// C-allocated vtable of function pointers). Keeping COM references typed as
// *comObject avoids uintptr->unsafe.Pointer conversions and stays 100% clean
// under go vet and checkptr.
type comObject struct {
	vtbl *uintptr
}

func makeGUID(d1 uint32, d2, d3 uint16, d4 ...byte) comGUID {
	var b [8]byte
	copy(b[:], d4)
	return comGUID{Data1: d1, Data2: d2, Data3: d3, Data4: b}
}

var (
	ole32DLL  = windows.NewLazySystemDLL("ole32.dll")
	d3d11DLL  = windows.NewLazySystemDLL("d3d11.dll")
	mfplatDLL = windows.NewLazySystemDLL("mfplat.dll")
	winmmDLL  = windows.NewLazySystemDLL("winmm.dll")

	procCoInitializeEx         = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize         = ole32DLL.NewProc("CoUninitialize")
	procCoTaskMemFree          = ole32DLL.NewProc("CoTaskMemFree")
	procD3D11CreateDevice      = d3d11DLL.NewProc("D3D11CreateDevice")
	procMFStartup              = mfplatDLL.NewProc("MFStartup")
	procMFShutdown             = mfplatDLL.NewProc("MFShutdown")
	procMFTEnumEx              = mfplatDLL.NewProc("MFTEnumEx")
	procMFTEnum2               = mfplatDLL.NewProc("MFTEnum2")
	procMFCreateAttributes     = mfplatDLL.NewProc("MFCreateAttributes")
	procMFCreateDXGIDeviceMgr  = mfplatDLL.NewProc("MFCreateDXGIDeviceManager")
	procMFCreateMediaType      = mfplatDLL.NewProc("MFCreateMediaType")
	procMFCreateSample         = mfplatDLL.NewProc("MFCreateSample")
	procMFCreateDXGISurfaceBuf = mfplatDLL.NewProc("MFCreateDXGISurfaceBuffer")
	procMFCreateMemoryBuffer   = mfplatDLL.NewProc("MFCreateMemoryBuffer")
	procDrawIconEx             = user32.NewProc("DrawIconEx")
	procTimeBeginPeriod        = winmmDLL.NewProc("timeBeginPeriod")
	procTimeEndPeriod          = winmmDLL.NewProc("timeEndPeriod")
)

const (
	coinitMultithreaded = 0x0
	mfVersionWin7Plus   = 0x00020070 // (MF_SDK_VERSION=2 << 16) | MF_API_VERSION=0x70

	d3dDriverTypeHardware          = 1
	d3d11SDKVersion                = 7
	d3d11CreateDeviceBGRA          = 0x20
	d3d11CreateDeviceVideo         = 0x800
	d3d11BindShaderResource        = 0x8
	d3d11BindRenderTarget          = 0x20
	d3d11ResourceMiscGDICompatible = 0x200

	dxgiFormatBGRA8 = 87
	dxgiFormatNV12  = 103

	dxgiErrWaitTimeout      = int32(-2005270489) // 0x887A0027
	dxgiErrAccessLost       = int32(-2005270490) // 0x887A0026
	dxgiErrDeviceRemoved    = int32(-2005270523) // 0x887A0005
	dxgiErrDeviceReset      = int32(-2005270521) // 0x887A0007
	mfErrNoEventsAvailable  = int32(-1072875904) // 0xC00D3E80
	mfErrTransformNeedInput = int32(-1072861838) // 0xC00D6D72
	mfErrTransformStreamChg = int32(-1072861855) // 0xC00D6D61

	mftEnumFlagHardware      = 0x00000004
	mftEnumFlagSortAndFilter = 0x00000040

	mftMsgFlush             = 0x00000000
	mftMsgDrain             = 0x00000001
	mftMsgSetD3DManager     = 0x00000002
	mftMsgNotifyBeginStream = 0x10000000
	mftMsgNotifyEndStream   = 0x10000001
	mftMsgNotifyEndOfStream = 0x10000002
	mftMsgNotifyStartStream = 0x10000003

	mftOutStreamProvidesSamples   = 0x100
	mftOutStreamCanProvideSamples = 0x200
	mftOutDataBufFormatChange     = 0x100

	mfEventFlagNoWait        = 1
	meTransformNeedInput     = 601
	meTransformHaveOutput    = 602
	meTransformDrainComplete = 603

	mfInterlaceProgressive = 2
	avEncRateControlCBR    = 0
	avEncH264ProfileBase   = 66
	avScenarioDisplayRem   = 1

	// D3D11_VIDEO_PROCESSOR_COLOR_SPACE bitfield values:
	//   bit 0: Usage (0 = Playback)
	//   bit 1: RGB_Range (0 = Full 0..255, 1 = Limited 16..235)
	//   bit 2: YCbCr_Matrix (0 = BT.601, 1 = BT.709)
	//   bits 4..5: Nominal_Range (1 = Studio 16..235, 2 = Full 0..255)
	d3d11ColorSpaceRGBFull     uint32 = 2 << 4            // RGB full range 0..255
	d3d11ColorSpaceBT709Studio uint32 = (1 << 2) | (1 << 4) // YCbCr BT.709 16..235
)

var (
	iidID3D10Multithread  = makeGUID(0x9b7e4e00, 0x342c, 0x4106, 0xa1, 0x9f, 0x4f, 0x27, 0x04, 0xf6, 0x89, 0xf0)
	iidIDXGIDevice        = makeGUID(0x54ec77fa, 0x1377, 0x44e6, 0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c)
	iidIDXGIOutput1       = makeGUID(0x00cddea8, 0x939b, 0x4b83, 0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc)
	iidIDXGISurface1      = makeGUID(0x4ae63092, 0x6327, 0x4c1b, 0x80, 0xae, 0xbf, 0xe1, 0x2e, 0xa3, 0x2b, 0x86)
	iidID3D11Texture2D    = makeGUID(0x6f15aaf2, 0xd208, 0x4e89, 0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c)
	iidID3D11VideoDevice  = makeGUID(0x10ec4d5b, 0x975a, 0x4689, 0xb9, 0xe4, 0xd0, 0xaa, 0xc3, 0x0f, 0xe3, 0x33)
	iidID3D11VideoContext = makeGUID(0x61f21c45, 0x3c0e, 0x4a74, 0x9c, 0xea, 0x67, 0x10, 0x0d, 0x9a, 0xd5, 0xe4)
	iidIMFTransform       = makeGUID(0xbf94c121, 0x5b05, 0x4e6f, 0x80, 0x00, 0xba, 0x59, 0x89, 0x61, 0x41, 0x4d)
	iidIMFMediaEventGen   = makeGUID(0x2cd0bd52, 0xbcd5, 0x4b89, 0xb6, 0x2c, 0xea, 0xdc, 0x0c, 0x03, 0x1e, 0x7d)
	iidICodecAPI          = makeGUID(0x901db4c7, 0x31ce, 0x41a2, 0x85, 0xdc, 0x8f, 0xa0, 0xbf, 0x41, 0xb8, 0xda)

	catVideoEncoder   = makeGUID(0xf79eac7d, 0xe545, 0x4387, 0xbd, 0xee, 0xd6, 0x47, 0xd7, 0xbd, 0xe4, 0x2a)
	mfMediaTypeVideo  = makeGUID(0x73646976, 0x0000, 0x0010, 0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71)
	mfVideoFormatH264 = makeGUID(0x34363248, 0x0000, 0x0010, 0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71)
	mfVideoFormatNV12 = makeGUID(0x3231564e, 0x0000, 0x0010, 0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71)

	attrMajorType          = makeGUID(0x48eba18e, 0xf8c9, 0x4687, 0xbf, 0x11, 0x0a, 0x74, 0xc9, 0xf9, 0x6a, 0x8f)
	attrSubtype            = makeGUID(0xf7e34c9a, 0x42e8, 0x4714, 0xb7, 0x4b, 0xcb, 0x29, 0xd7, 0x2c, 0x35, 0xe5)
	attrAvgBitrate         = makeGUID(0x20332624, 0xfb0d, 0x4d9e, 0xbd, 0x0d, 0xcb, 0xf6, 0x78, 0x6c, 0x10, 0x2e)
	attrInterlaceMode      = makeGUID(0xe2724bb8, 0xe676, 0x4806, 0xb4, 0xb2, 0xa8, 0xd6, 0xef, 0xb4, 0x4c, 0xcd)
	attrFrameSize          = makeGUID(0x1652c33d, 0xd6b2, 0x4012, 0xb8, 0x34, 0x72, 0x03, 0x08, 0x49, 0xa3, 0x7d)
	attrFrameRate          = makeGUID(0xc459a2e8, 0x3d2c, 0x4e44, 0xb1, 0x32, 0xfe, 0xe5, 0x15, 0x6c, 0x7b, 0xb0)
	attrPixelAspectRatio   = makeGUID(0xc6376a1e, 0x8d0a, 0x4027, 0xbe, 0x45, 0x6d, 0x9a, 0x0a, 0xd3, 0x9b, 0xb6)
	attrMPEG2Profile       = makeGUID(0xad76a80b, 0x2d5c, 0x4e0b, 0xb3, 0x75, 0x64, 0xe5, 0x20, 0x13, 0x70, 0x36)
	attrMPEGSeqHeader      = makeGUID(0x3c036de7, 0x3ad0, 0x4c9e, 0x92, 0x16, 0xee, 0x6d, 0x6a, 0xc2, 0x1c, 0xb3)
	attrYUVMatrix          = makeGUID(0x3e23d450, 0x2c75, 0x4d25, 0xa0, 0x0e, 0xb9, 0x16, 0x70, 0xd1, 0x23, 0x27)
	attrNominalRange       = makeGUID(0xc21b8ee5, 0xb956, 0x4071, 0x8d, 0xaf, 0x32, 0x5e, 0xdf, 0x5c, 0xab, 0x11)
	attrVideoPrimaries     = makeGUID(0xdbfbe4d7, 0x0740, 0x4ee0, 0x81, 0x92, 0x85, 0x0a, 0xb0, 0xe2, 0x19, 0x35)
	attrTransferFunc       = makeGUID(0x5fb0fce9, 0xbe5c, 0x4935, 0xa8, 0x11, 0xec, 0x83, 0x8f, 0x8e, 0xed, 0x93)
	attrTransformAsync     = makeGUID(0xf81a699a, 0x649a, 0x497d, 0x8c, 0x73, 0x29, 0xf8, 0xfe, 0xd6, 0xad, 0x7a)
	attrTransformAsyncUnlk = makeGUID(0xe5666d6b, 0x3422, 0x4eb6, 0xa4, 0x21, 0xda, 0x7d, 0xb1, 0xf8, 0xe2, 0x07)
	attrD3D11Aware         = makeGUID(0x206b4fc8, 0xfcf9, 0x4c51, 0xaf, 0xe3, 0x97, 0x64, 0x36, 0x9e, 0x33, 0xa0)
	attrFriendlyName       = makeGUID(0x314ffbae, 0x5b41, 0x4c95, 0x9c, 0x19, 0x4e, 0x7d, 0x58, 0x6f, 0xac, 0xe3)
	attrAdapterLUID        = makeGUID(0x1d39518c, 0xe220, 0x4da8, 0xa0, 0x7f, 0xba, 0x17, 0x25, 0x52, 0xd6, 0xb1)
	attrCleanPoint         = makeGUID(0x9cdf01d8, 0xa0f0, 0x43ba, 0xb0, 0x77, 0xea, 0xa0, 0x6c, 0xbd, 0x72, 0x8a)

	codecLowLatency    = makeGUID(0x9c27891a, 0xed7a, 0x40e1, 0x88, 0xe8, 0xb2, 0x27, 0x27, 0xa0, 0x24, 0xee)
	codecRateControl   = makeGUID(0x1c0608e9, 0x370c, 0x4710, 0x8a, 0x58, 0xcb, 0x61, 0x81, 0xc4, 0x24, 0x23)
	codecMeanBitrate   = makeGUID(0xf7222374, 0x2144, 0x4815, 0xb5, 0x50, 0xa3, 0x7f, 0x8e, 0x12, 0xee, 0x52)
	codecMaxBitrate    = makeGUID(0x9651eae4, 0x39b9, 0x4ebf, 0x85, 0xef, 0xd7, 0xf4, 0x44, 0xec, 0x74, 0x65)
	codecGOPSize       = makeGUID(0x95f31b26, 0x95a4, 0x41aa, 0x93, 0x03, 0x24, 0x6a, 0x7f, 0xc6, 0xee, 0xf1)
	codecForceKeyFrame = makeGUID(0x398c1b98, 0x8353, 0x475a, 0x9e, 0xf2, 0x8f, 0x26, 0x5d, 0x26, 0x03, 0x45)
	codecScenarioInfo  = makeGUID(0xb28a6e64, 0x3ff9, 0x446a, 0x8a, 0x4b, 0x0d, 0x7a, 0x53, 0x41, 0x32, 0x36)
	codecCABAC         = makeGUID(0xee6cad62, 0xd305, 0x4248, 0xa5, 0x0e, 0xe1, 0xb2, 0x55, 0xf7, 0xca, 0xf8)
)

// COM / DXGI / D3D11 / Media Foundation struct layouts (amd64).
type comVariant struct {
	vt  uint16
	r1  uint16
	r2  uint16
	r3  uint16
	val uint64
	pad uint64
}

func varBool(b bool) comVariant {
	var v uint64
	if b {
		v = 0xFFFF // VARIANT_TRUE
	}
	return comVariant{vt: 11, val: v} // VT_BOOL
}

func varUI4(u uint32) comVariant {
	return comVariant{vt: 19, val: uint64(u)} // VT_UI4
}

type mftRegTypeInfo struct {
	major   comGUID
	subtype comGUID
}

type dxgiAdapterDesc struct {
	Description           [128]uint16
	VendorId              uint32
	DeviceId              uint32
	SubSysId              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	AdapterLuid           uint64
}

type dxgiOutputDesc struct {
	DeviceName        [32]uint16
	Left, Top         int32
	Right, Bottom     int32
	AttachedToDesktop int32
	Rotation          uint32
	Monitor           uintptr
}

type dxgiFrameInfo struct {
	LastPresentTime     int64
	LastMouseUpdateTime int64
	AccumulatedFrames   uint32
	RectsCoalesced      int32
	ProtectedMaskedOut  int32
	PtrX, PtrY          int32
	PtrVisible          int32
	TotalMetadataSize   uint32
	PointerShapeSize    uint32
}

type d3d11Tex2DDesc struct {
	Width, Height, MipLevels, ArraySize uint32
	Format                              uint32
	SampleCount, SampleQuality          uint32
	Usage, BindFlags, CPUAccess, Misc   uint32
}

type d3d11VPContentDesc struct {
	InputFrameFormat          uint32
	InRateNum, InRateDen      uint32
	InputWidth, InputHeight   uint32
	OutRateNum, OutRateDen    uint32
	OutputWidth, OutputHeight uint32
	Usage                     uint32
}

type d3d11VPIVDesc struct {
	FourCC        uint32
	ViewDimension uint32
	MipSlice      uint32
	ArraySlice    uint32
}

type d3d11VPOVDesc struct {
	ViewDimension uint32
	MipSlice      uint32
	FirstArray    uint32
	ArraySize     uint32
}

type d3d11VPStream struct {
	Enable                                  int32
	OutputIndex                             uint32
	InputFrameOrField                       uint32
	PastFrames                              uint32
	FutureFrames                            uint32
	ppPast, pInput, ppFuture                uintptr
	ppPastRight, pInputRight, ppFutureRight uintptr
}

type mftOutputStreamInfo struct {
	Flags, Size, Alignment uint32
}

type mftOutputDataBuf struct {
	StreamID uint32
	_        uint32
	Sample   *comObject
	Status   uint32
	_        uint32
	Events   *comObject
}

func comAddr(obj *comObject) uintptr { return uintptr(unsafe.Pointer(obj)) }

func comCall(obj *comObject, idx int, args ...uintptr) uintptr {
	fn := *(*uintptr)(unsafe.Add(unsafe.Pointer(obj.vtbl), uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	var stack [12]uintptr
	if 1+len(args) <= len(stack) {
		stack[0] = uintptr(unsafe.Pointer(obj))
		copy(stack[1:], args)
		r, _, _ := syscall.SyscallN(fn, stack[:1+len(args)]...)
		return r
	}
	all := make([]uintptr, 1+len(args))
	all[0] = uintptr(unsafe.Pointer(obj))
	copy(all[1:], args)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

func comRelease(obj *comObject) {
	if obj != nil {
		comCall(obj, 2)
	}
}

func comQI(obj *comObject, iid *comGUID) (*comObject, int32) {
	var out *comObject
	hr := int32(comCall(obj, 0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out))))
	return out, hr
}

func hrErr(op string, hr int32) error {
	return fmt.Errorf("%s: hr=0x%08x", op, uint32(hr))
}

func packU64(hi, lo uint32) uint64 { return (uint64(hi) << 32) | uint64(lo) }

func mfAttrString(attr *comObject, key *comGUID) string {
	var ln uint32
	if int32(comCall(attr, 11, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&ln)))) < 0 || ln == 0 {
		return ""
	}
	buf := make([]uint16, ln+1)
	if int32(comCall(attr, 12, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)) < 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

func mfAttrBlob(attr *comObject, key *comGUID) []byte {
	var sz uint32
	if int32(comCall(attr, 14, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&sz)))) < 0 || sz == 0 || sz > 64*1024 {
		return nil
	}
	buf := make([]byte, sz)
	if int32(comCall(attr, 15, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&buf[0])), uintptr(sz), 0)) < 0 {
		return nil
	}
	return buf
}

// Reference-counted Media Foundation platform init/shutdown.
var (
	mfInitMu   sync.Mutex
	mfInitRefs int
)

func mfAcquire() error {
	mfInitMu.Lock()
	defer mfInitMu.Unlock()
	if mfInitRefs == 0 {
		if err := mfplatDLL.Load(); err != nil {
			return err
		}
		if err := d3d11DLL.Load(); err != nil {
			return err
		}
		hr, _, _ := procMFStartup.Call(mfVersionWin7Plus, 0)
		if int32(hr) < 0 {
			return hrErr("MFStartup", int32(hr))
		}
	}
	mfInitRefs++
	return nil
}

func mfRelease() {
	mfInitMu.Lock()
	defer mfInitMu.Unlock()
	if mfInitRefs <= 0 {
		return
	}
	mfInitRefs--
	if mfInitRefs == 0 {
		procMFShutdown.Call()
	}
}

// drawCursorOnDXGISurface overlays the current Windows hardware pointer onto a
// GDI-compatible BGRA D3D11 surface. Must run on the thread attached to the
// current input desktop.
func drawCursorOnDXGISurface(surf *comObject, ci cursorInfoW, originX, originY int32) {
	var hdc uintptr
	if int32(comCall(surf, 11, 0, uintptr(unsafe.Pointer(&hdc)))) < 0 { // IDXGISurface1::GetDC(FALSE)
		return
	}
	if (ci.flags&cursorShowing) != 0 && ci.cursor != 0 {
		var ii iconInfoW
		if r, _, _ := procGetIconInfo.Call(ci.cursor, uintptr(unsafe.Pointer(&ii))); r != 0 {
			if ii.hbmMask != 0 {
				procDeleteObject.Call(ii.hbmMask)
			}
			if ii.hbmColor != 0 {
				procDeleteObject.Call(ii.hbmColor)
			}
			x := ci.x - originX - int32(ii.hotX)
			y := ci.y - originY - int32(ii.hotY)
			procDrawIconEx.Call(hdc, uintptr(x), uintptr(y), ci.cursor, 0, 0, 0, 0, 3) // DI_NORMAL
		}
	}
	comCall(surf, 12, 0) // IDXGISurface1::ReleaseDC(NULL)
}
