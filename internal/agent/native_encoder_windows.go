//go:build windows

package agent

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	nv12RingSize     = 3
	keyframeThrottle = 200 * time.Millisecond
	nativeGOPSeconds = 5 // long periodic GOP; instant IDR is driven by PLI/Switch
)

// nativeEncoder owns one stream's GPU VideoProcessor, 3-surface NV12 VRAM ring,
// and Windows Media Foundation hardware H.264 encoder (NVENC / AMF / QSV / MF).
// All methods are called from the owning stream's locked COM thread.
type nativeEncoder struct {
	hub *nativeHub

	// GPU scaling + BGRA->NV12 views bound to hub surfaces.
	surfGen     uint64
	srcW, srcH  int
	maxW        int
	dstW, dstH  int
	vpEnum      *comObject
	vp          *comObject
	inViewClean *comObject
	inViewMouse *comObject
	nv12Tex     [nv12RingSize]*comObject
	outView     [nv12RingSize]*comObject

	// Hardware MFT encoder state.
	act             *comObject
	mft             *comObject
	capi            *comObject
	evGen           *comObject
	isAsync         bool
	providesSamples bool
	outBufSize      uint32
	friendlyName    string
	encID           string
	needInput       int

	fps, kbps   int
	frameIdx    int64
	lastForceKF time.Time
	parser      annexBParser
}

func newNativeEncoder(hub *nativeHub, p Profile, preferEnc string) (*nativeEncoder, error) {
	si, err := hub.surfaceInfo()
	if err != nil {
		return nil, err
	}
	if si.srcW < 2 || si.srcH < 2 {
		return nil, errors.New("desktop size unavailable")
	}
	dstW, dstH := calcOutputSize(si.srcW, si.srcH, p.Width)
	e := &nativeEncoder{
		hub:     hub,
		surfGen: si.surfGen,
		srcW:    si.srcW,
		srcH:    si.srcH,
		maxW:    p.Width,
		dstW:    dstW,
		dstH:    dstH,
		fps:     max(p.FPS, 5),
		kbps:    max(p.Kbps, 100),
	}
	if err := e.initVideoProcessor(si); err != nil {
		e.Close()
		return nil, err
	}
	if err := e.initMFT(preferEnc); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *nativeEncoder) initVideoProcessor(si hubSurfaceInfo) error {
	e.closeVideoProcessor()
	e.surfGen, e.srcW, e.srcH = si.surfGen, si.srcW, si.srcH

	return e.hub.call(func() error {
		vpDesc := d3d11VPContentDesc{
			InputFrameFormat: 0,
			InRateNum:        uint32(e.fps), InRateDen: 1,
			InputWidth: uint32(e.srcW), InputHeight: uint32(e.srcH),
			OutRateNum: uint32(e.fps), OutRateDen: 1,
			OutputWidth: uint32(e.dstW), OutputHeight: uint32(e.dstH),
			Usage: 0,
		}
		if r := int32(comCall(e.hub.vdev, 10, uintptr(unsafe.Pointer(&vpDesc)), uintptr(unsafe.Pointer(&e.vpEnum)))); r < 0 {
			return hrErr("CreateVideoProcessorEnumerator", r)
		}
		if r := int32(comCall(e.hub.vdev, 4, comAddr(e.vpEnum), 0, uintptr(unsafe.Pointer(&e.vp)))); r < 0 {
			return hrErr("CreateVideoProcessor", r)
		}

		// Configure exact RGB full-range -> BT.709 studio NV12 conversion.
		inCS := d3d11ColorSpaceRGBFull
		outCS := d3d11ColorSpaceBT709Studio
		comCall(e.hub.vctx, 28, comAddr(e.vp), 0, uintptr(unsafe.Pointer(&inCS))) // VideoProcessorSetStreamColorSpace
		comCall(e.hub.vctx, 15, comAddr(e.vp), uintptr(unsafe.Pointer(&outCS)))   // VideoProcessorSetOutputColorSpace

		ivd := d3d11VPIVDesc{ViewDimension: 1}
		if r := int32(comCall(e.hub.vdev, 8, comAddr(si.bgraClean), comAddr(e.vpEnum), uintptr(unsafe.Pointer(&ivd)), uintptr(unsafe.Pointer(&e.inViewClean)))); r < 0 {
			return hrErr("CreateVideoProcessorInputView(clean)", r)
		}
		if si.bgraMouse != nil {
			if r := int32(comCall(e.hub.vdev, 8, comAddr(si.bgraMouse), comAddr(e.vpEnum), uintptr(unsafe.Pointer(&ivd)), uintptr(unsafe.Pointer(&e.inViewMouse)))); r < 0 {
				e.inViewMouse = nil
			}
		}

		nv12Desc := d3d11Tex2DDesc{
			Width: uint32(e.dstW), Height: uint32(e.dstH),
			MipLevels: 1, ArraySize: 1, Format: dxgiFormatNV12,
			SampleCount: 1, BindFlags: d3d11BindRenderTarget,
		}
		ovd := d3d11VPOVDesc{ViewDimension: 1}
		for i := 0; i < nv12RingSize; i++ {
			if r := int32(comCall(e.hub.dev, 5, uintptr(unsafe.Pointer(&nv12Desc)), 0, uintptr(unsafe.Pointer(&e.nv12Tex[i])))); r < 0 {
				return hrErr("CreateTexture2D(NV12)", r)
			}
			if r := int32(comCall(e.hub.vdev, 9, comAddr(e.nv12Tex[i]), comAddr(e.vpEnum), uintptr(unsafe.Pointer(&ovd)), uintptr(unsafe.Pointer(&e.outView[i])))); r < 0 {
				return hrErr("CreateVideoProcessorOutputView(NV12)", r)
			}
		}
		return nil
	})
}

func (e *nativeEncoder) closeVideoProcessor() {
	for i := 0; i < nv12RingSize; i++ {
		comRelease(e.outView[i])
		comRelease(e.nv12Tex[i])
		e.outView[i], e.nv12Tex[i] = nil, nil
	}
	comRelease(e.inViewMouse)
	comRelease(e.inViewClean)
	comRelease(e.vp)
	comRelease(e.vpEnum)
	e.inViewMouse, e.inViewClean, e.vp, e.vpEnum = nil, nil, nil, nil
}

type mftCandidate struct {
	act          *comObject
	friendlyName string
	encID        string
	score        int
}

func enumerateHardwareH264MFTs(adapterLUID uint64, vendorID uint32, preferEnc string) ([]mftCandidate, func(), error) {
	outInfo := mftRegTypeInfo{major: mfMediaTypeVideo, subtype: mfVideoFormatH264}
	const flags = mftEnumFlagHardware | mftEnumFlagSortAndFilter

	var actsPtr **comObject
	var count uint32
	enumOK := false

	// Prefer MFTEnum2 with MFT_ENUM_ADAPTER_LUID (Windows 10 1703+) so hybrid
	// dual-GPU laptops pick the hardware encoder on the display adapter first.
	if adapterLUID != 0 && procMFTEnum2.Find() == nil && procMFCreateAttributes.Find() == nil {
		var attrs *comObject
		if hr, _, _ := procMFCreateAttributes.Call(uintptr(unsafe.Pointer(&attrs)), 1); int32(hr) >= 0 && attrs != nil {
			luid := adapterLUID
			comCall(attrs, 26, uintptr(unsafe.Pointer(&attrAdapterLUID)), uintptr(unsafe.Pointer(&luid)), 8) // SetBlob
			hr2, _, _ := procMFTEnum2.Call(
				uintptr(unsafe.Pointer(&catVideoEncoder)),
				flags,
				0,
				uintptr(unsafe.Pointer(&outInfo)),
				comAddr(attrs),
				uintptr(unsafe.Pointer(&actsPtr)),
				uintptr(unsafe.Pointer(&count)),
			)
			comRelease(attrs)
			if int32(hr2) >= 0 && count > 0 {
				enumOK = true
			} else if actsPtr != nil {
				procCoTaskMemFree.Call(uintptr(unsafe.Pointer(actsPtr)))
				actsPtr, count = nil, 0
			}
		}
	}

	if !enumOK {
		hr, _, _ := procMFTEnumEx.Call(
			uintptr(unsafe.Pointer(&catVideoEncoder)),
			flags,
			0,
			uintptr(unsafe.Pointer(&outInfo)),
			uintptr(unsafe.Pointer(&actsPtr)),
			uintptr(unsafe.Pointer(&count)),
		)
		if int32(hr) < 0 {
			return nil, nil, hrErr("MFTEnumEx", int32(hr))
		}
	}
	if count == 0 || actsPtr == nil {
		if actsPtr != nil {
			procCoTaskMemFree.Call(uintptr(unsafe.Pointer(actsPtr)))
		}
		return nil, nil, errors.New("no hardware H.264 MFT found")
	}

	acts := unsafe.Slice(actsPtr, count)
	cands := make([]mftCandidate, len(acts))
	for i, a := range acts {
		name := mfAttrString(a, &attrFriendlyName)
		id := classifyMFTEncoder(name)
		score := 0
		if preferEnc != "" && id == preferEnc {
			score += 100
		}
		switch vendorID {
		case 0x10DE: // NVIDIA
			if id == "native_nvenc" {
				score += 50
			}
		case 0x1002: // AMD
			if id == "native_amf" {
				score += 50
			}
		case 0x8086: // Intel
			if id == "native_qsv" {
				score += 50
			}
		}
		cands[i] = mftCandidate{act: a, friendlyName: name, encID: id, score: score}
	}
	// Stable insertion sort by descending score.
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && cands[j].score > cands[j-1].score; j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	cleanup := func() {
		for _, c := range cands {
			if c.act != nil {
				comRelease(c.act)
			}
		}
		procCoTaskMemFree.Call(uintptr(unsafe.Pointer(actsPtr)))
	}
	return cands, cleanup, nil
}

func (e *nativeEncoder) initMFT(preferEnc string) error {
	e.closeMFT()
	cands, cleanup, err := enumerateHardwareH264MFTs(e.hub.adapterLUID, e.hub.vendorID, preferEnc)
	if err != nil {
		return err
	}
	defer cleanup()

	var lastErr error
	for i := range cands {
		c := &cands[i]
		if preferEnc != "" && preferEnc != "native" && isNativeEncoder(preferEnc) && c.encID != preferEnc {
			continue
		}
		if err := e.tryActivateMFT(c); err != nil {
			lastErr = fmt.Errorf("%s: %w", c.friendlyName, err)
			e.closeMFT()
			continue
		}
		e.act = c.act
		c.act = nil
		return nil
	}
	if lastErr == nil {
		return errors.New("no matching hardware H.264 MFT available")
	}
	return lastErr
}

func (e *nativeEncoder) tryActivateMFT(c *mftCandidate) error {
	var mft *comObject
	if r := int32(comCall(c.act, 33, uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&mft)))); r < 0 {
		return hrErr("ActivateObject", r)
	}
	e.mft = mft
	e.friendlyName = c.friendlyName
	e.encID = c.encID

	var mftAttr *comObject
	if r := int32(comCall(mft, 8, uintptr(unsafe.Pointer(&mftAttr)))); r >= 0 && mftAttr != nil {
		var isAsync, d3d11Aware uint32
		_ = comCall(mftAttr, 7, uintptr(unsafe.Pointer(&attrTransformAsync)), uintptr(unsafe.Pointer(&isAsync)))
		_ = comCall(mftAttr, 7, uintptr(unsafe.Pointer(&attrD3D11Aware)), uintptr(unsafe.Pointer(&d3d11Aware)))
		e.isAsync = isAsync != 0
		if e.isAsync {
			if r := int32(comCall(mftAttr, 21, uintptr(unsafe.Pointer(&attrTransformAsyncUnlk)), 1)); r < 0 {
				comRelease(mftAttr)
				return hrErr("MF_TRANSFORM_ASYNC_UNLOCK", r)
			}
		}
		comRelease(mftAttr)
	}

	// Bind the hub's D3D11 Device Manager for zero-copy VRAM input.
	if r := int32(comCall(mft, 23, mftMsgSetD3DManager, comAddr(e.hub.dxgiMgr))); r < 0 {
		return hrErr("MFT_MESSAGE_SET_D3D_MANAGER", r)
	}

	if capi, hr32 := comQI(mft, &iidICodecAPI); hr32 >= 0 {
		e.capi = capi
		e.applyInitialCodecAPI()
	}

	if err := e.configureMediaTypes(); err != nil {
		return err
	}

	// Seed SPS/PPS if the MFT provides a sequence header ahead of frame 0.
	var curOut *comObject
	if int32(comCall(mft, 18, 0, uintptr(unsafe.Pointer(&curOut)))) >= 0 && curOut != nil {
		if hdr := mfAttrBlob(curOut, &attrMPEGSeqHeader); len(hdr) > 0 {
			e.parser.SetSequenceHeader(hdr)
		}
		comRelease(curOut)
	}

	var osi mftOutputStreamInfo
	if r := int32(comCall(mft, 7, 0, uintptr(unsafe.Pointer(&osi)))); r < 0 {
		return hrErr("GetOutputStreamInfo", r)
	}
	e.providesSamples = (osi.Flags & (mftOutStreamProvidesSamples | mftOutStreamCanProvideSamples)) != 0
	e.outBufSize = osi.Size
	if e.outBufSize < 512*1024 {
		e.outBufSize = 512 * 1024
	}

	if e.isAsync {
		evGen, hr32 := comQI(mft, &iidIMFMediaEventGen)
		if hr32 < 0 {
			return hrErr("QI IMFMediaEventGenerator", hr32)
		}
		e.evGen = evGen
	}

	if r := int32(comCall(mft, 23, mftMsgNotifyBeginStream, 0)); r < 0 {
		return hrErr("MFT_MESSAGE_NOTIFY_BEGIN_STREAMING", r)
	}
	if r := int32(comCall(mft, 23, mftMsgNotifyStartStream, 0)); r < 0 {
		return hrErr("MFT_MESSAGE_NOTIFY_START_OF_STREAM", r)
	}
	e.needInput = 0
	return nil
}

func (e *nativeEncoder) applyInitialCodecAPI() {
	if e.capi == nil {
		return
	}
	set := func(k *comGUID, v comVariant) {
		comCall(e.capi, 9, uintptr(unsafe.Pointer(k)), uintptr(unsafe.Pointer(&v)))
	}
	bps := uint32(e.kbps * 1000)
	gop := uint32(max(e.fps*nativeGOPSeconds, 150))
	set(&codecLowLatency, varBool(true))
	set(&codecRateControl, varUI4(avEncRateControlCBR))
	set(&codecMeanBitrate, varUI4(bps))
	set(&codecMaxBitrate, varUI4(bps))
	set(&codecGOPSize, varUI4(gop))
	set(&codecScenarioInfo, varUI4(avScenarioDisplayRem))
	set(&codecCABAC, varBool(false))
}

func (e *nativeEncoder) configureMediaTypes() error {
	var outType, inType *comObject
	hr, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&outType)))
	if int32(hr) < 0 {
		return hrErr("MFCreateMediaType(out)", int32(hr))
	}
	defer comRelease(outType)

	bps := uintptr(e.kbps * 1000)
	comCall(outType, 24, uintptr(unsafe.Pointer(&attrMajorType)), uintptr(unsafe.Pointer(&mfMediaTypeVideo)))
	comCall(outType, 24, uintptr(unsafe.Pointer(&attrSubtype)), uintptr(unsafe.Pointer(&mfVideoFormatH264)))
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrAvgBitrate)), bps)
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrInterlaceMode)), mfInterlaceProgressive)
	comCall(outType, 22, uintptr(unsafe.Pointer(&attrFrameSize)), uintptr(packU64(uint32(e.dstW), uint32(e.dstH))))
	comCall(outType, 22, uintptr(unsafe.Pointer(&attrFrameRate)), uintptr(packU64(uint32(e.fps), 1)))
	comCall(outType, 22, uintptr(unsafe.Pointer(&attrPixelAspectRatio)), uintptr(packU64(1, 1)))
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrMPEG2Profile)), avEncH264ProfileBase)
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrYUVMatrix)), 1)      // BT.709
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrNominalRange)), 2)   // 16..235
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrVideoPrimaries)), 2) // BT.709
	comCall(outType, 21, uintptr(unsafe.Pointer(&attrTransferFunc)), 5)   // BT.709
	if r := int32(comCall(e.mft, 16, 0, comAddr(outType), 0)); r < 0 {
		return hrErr("SetOutputType(H264)", r)
	}

	hr, _, _ = procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&inType)))
	if int32(hr) < 0 {
		return hrErr("MFCreateMediaType(in)", int32(hr))
	}
	defer comRelease(inType)
	comCall(inType, 24, uintptr(unsafe.Pointer(&attrMajorType)), uintptr(unsafe.Pointer(&mfMediaTypeVideo)))
	comCall(inType, 24, uintptr(unsafe.Pointer(&attrSubtype)), uintptr(unsafe.Pointer(&mfVideoFormatNV12)))
	comCall(inType, 21, uintptr(unsafe.Pointer(&attrInterlaceMode)), mfInterlaceProgressive)
	comCall(inType, 22, uintptr(unsafe.Pointer(&attrFrameSize)), uintptr(packU64(uint32(e.dstW), uint32(e.dstH))))
	comCall(inType, 22, uintptr(unsafe.Pointer(&attrFrameRate)), uintptr(packU64(uint32(e.fps), 1)))
	comCall(inType, 22, uintptr(unsafe.Pointer(&attrPixelAspectRatio)), uintptr(packU64(1, 1)))
	comCall(inType, 21, uintptr(unsafe.Pointer(&attrYUVMatrix)), 1)
	comCall(inType, 21, uintptr(unsafe.Pointer(&attrNominalRange)), 2)
	if r := int32(comCall(e.mft, 15, 0, comAddr(inType), 0)); r < 0 {
		return hrErr("SetInputType(NV12)", r)
	}
	return nil
}

// setBitrate updates target bitrate in-place via ICodecAPI without restarting.
func (e *nativeEncoder) setBitrate(kbps int) bool {
	kbps = max(kbps, 100)
	if kbps == e.kbps {
		return true
	}
	e.kbps = kbps
	if e.capi == nil {
		return false
	}
	v := varUI4(uint32(kbps * 1000))
	r := int32(comCall(e.capi, 9, uintptr(unsafe.Pointer(&codecMeanBitrate)), uintptr(unsafe.Pointer(&v))))
	comCall(e.capi, 9, uintptr(unsafe.Pointer(&codecMaxBitrate)), uintptr(unsafe.Pointer(&v)))
	return r >= 0
}

// forceKeyFrame asks the hardware MFT to emit an IDR keyframe on the next input.
func (e *nativeEncoder) forceKeyFrame() {
	if e.capi == nil {
		return
	}
	now := time.Now()
	if !e.lastForceKF.IsZero() && now.Sub(e.lastForceKF) < keyframeThrottle {
		return
	}
	e.lastForceKF = now
	v := varUI4(1)
	comCall(e.capi, 9, uintptr(unsafe.Pointer(&codecForceKeyFrame)), uintptr(unsafe.Pointer(&v)))
}

// reconfigureSize rebuilds VideoProcessor + NV12 ring + MFT inside the same
// process when output resolution or desktop resolution changes, keeping the
// live DXGI capture hub intact.
func (e *nativeEncoder) reconfigureSize(p Profile) error {
	si, err := e.hub.surfaceInfo()
	if err != nil {
		return err
	}
	dstW, dstH := calcOutputSize(si.srcW, si.srcH, p.Width)
	prefer := e.encID
	e.maxW = p.Width
	e.dstW, e.dstH = dstW, dstH
	e.fps = max(p.FPS, 5)
	e.kbps = max(p.Kbps, 100)
	e.parser = annexBParser{}
	if err := e.initVideoProcessor(si); err != nil {
		return err
	}
	return e.initMFT(prefer)
}

func (e *nativeEncoder) closeMFT() {
	if e.mft != nil {
		comCall(e.mft, 23, mftMsgNotifyEndOfStream, 0)
		comCall(e.mft, 23, mftMsgNotifyEndStream, 0)
	}
	comRelease(e.evGen)
	comRelease(e.capi)
	comRelease(e.mft)
	if e.act != nil {
		comCall(e.act, 34) // IMFActivate::ShutdownObject
		comRelease(e.act)
	}
	e.evGen, e.capi, e.mft, e.act = nil, nil, nil, nil
}

func (e *nativeEncoder) Close() {
	e.closeMFT()
	e.closeVideoProcessor()
}

// drainOutput pulls all ready encoded frames from the MFT and passes them to emit.
func (e *nativeEncoder) drainOutput(emit func(fr *Frame)) error {
	if e.isAsync {
		for {
			var ev *comObject
			r := int32(comCall(e.evGen, 3, mfEventFlagNoWait, uintptr(unsafe.Pointer(&ev))))
			if r == mfErrNoEventsAvailable || r < 0 || ev == nil {
				return nil
			}
			var et uint32
			comCall(ev, 33, uintptr(unsafe.Pointer(&et)))
			comRelease(ev)
			switch et {
			case meTransformNeedInput:
				e.needInput++
			case meTransformHaveOutput:
				if err := e.readOneOutput(emit); err != nil {
					return err
				}
			}
		}
	}
	for {
		err := e.readOneOutput(emit)
		if errors.Is(err, errMFNeedMoreInput) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

var errMFNeedMoreInput = errors.New("mf need more input")

func (e *nativeEncoder) readOneOutput(emit func(fr *Frame)) error {
	var ob mftOutputDataBuf
	if !e.providesSamples {
		var s, mb *comObject
		if hr, _, _ := procMFCreateSample.Call(uintptr(unsafe.Pointer(&s))); int32(hr) < 0 {
			return hrErr("MFCreateSample(out)", int32(hr))
		}
		if hr, _, _ := procMFCreateMemoryBuffer.Call(uintptr(e.outBufSize), uintptr(unsafe.Pointer(&mb))); int32(hr) < 0 {
			comRelease(s)
			return hrErr("MFCreateMemoryBuffer", int32(hr))
		}
		comCall(s, 42, comAddr(mb))
		comRelease(mb)
		ob.Sample = s
	}
	var status uint32
	r := int32(comCall(e.mft, 25, 0, 1, uintptr(unsafe.Pointer(&ob)), uintptr(unsafe.Pointer(&status))))
	if ob.Events != nil {
		comRelease(ob.Events)
	}
	if r == mfErrTransformNeedInput {
		comRelease(ob.Sample)
		return errMFNeedMoreInput
	}
	if r == mfErrTransformStreamChg || (ob.Status&mftOutDataBufFormatChange) != 0 {
		comRelease(ob.Sample)
		var avail *comObject
		if int32(comCall(e.mft, 14, 0, 0, uintptr(unsafe.Pointer(&avail)))) >= 0 && avail != nil {
			_ = comCall(e.mft, 16, 0, comAddr(avail), 0)
			if hdr := mfAttrBlob(avail, &attrMPEGSeqHeader); len(hdr) > 0 {
				e.parser.SetSequenceHeader(hdr)
			}
			comRelease(avail)
		}
		return nil
	}
	if r < 0 {
		comRelease(ob.Sample)
		return hrErr("ProcessOutput", r)
	}
	if ob.Sample == nil {
		return nil
	}
	defer comRelease(ob.Sample)

	var clean uint32
	_ = comCall(ob.Sample, 7, uintptr(unsafe.Pointer(&attrCleanPoint)), uintptr(unsafe.Pointer(&clean)))
	var ts100ns int64
	_ = comCall(ob.Sample, 35, uintptr(unsafe.Pointer(&ts100ns))) // GetSampleTime

	var mb *comObject
	if r := int32(comCall(ob.Sample, 41, uintptr(unsafe.Pointer(&mb)))); r < 0 {
		return hrErr("ConvertToContiguousBuffer", r)
	}
	defer comRelease(mb)

	var dataPtr *byte
	var maxLen, curLen uint32
	if r := int32(comCall(mb, 3, uintptr(unsafe.Pointer(&dataPtr)), uintptr(unsafe.Pointer(&maxLen)), uintptr(unsafe.Pointer(&curLen)))); r < 0 {
		return hrErr("IMFMediaBuffer.Lock", r)
	}
	var fr *Frame
	if curLen > 0 && dataPtr != nil {
		raw := unsafe.Slice(dataPtr, curLen)
		fr = e.parser.Parse(raw, ts100ns/10_000, clean != 0)
	}
	comCall(mb, 4) // Unlock
	if fr != nil {
		if fr.Width == 0 {
			fr.Width, fr.Height = e.dstW, e.dstH
		}
		emit(fr)
	}
	return nil
}

// step captures one frame (zero-copy VRAM), submits it to the hardware MFT,
// and drains any encoded H.264 frames.
func (e *nativeEncoder) step(drawMouse bool, captureTSMs int64, emit func(fr *Frame)) (submitted bool, err error) {
	if err := e.drainOutput(emit); err != nil {
		return false, err
	}
	if e.isAsync && e.needInput == 0 {
		return false, nil
	}
	slot := int(e.frameIdx % nv12RingSize)
	changed, err := e.hub.captureAndBlt(drawMouse, e.surfGen, e.vp, e.inViewClean, e.inViewMouse, e.outView[slot])
	if err != nil {
		return false, err
	}
	if changed {
		// Desktop resolution changed: rebuild VideoProcessor & MFT in-place
		// using the stream's configured maxWidth (not the clamped old dstW).
		if err := e.reconfigureSize(Profile{Width: e.maxW, FPS: e.fps, Kbps: e.kbps}); err != nil {
			return false, err
		}
		return false, nil
	}

	var buf, samp *comObject
	hr, _, _ := procMFCreateDXGISurfaceBuf.Call(uintptr(unsafe.Pointer(&iidID3D11Texture2D)), comAddr(e.nv12Tex[slot]), 0, 0, uintptr(unsafe.Pointer(&buf)))
	if int32(hr) < 0 {
		return false, hrErr("MFCreateDXGISurfaceBuffer", int32(hr))
	}
	hr, _, _ = procMFCreateSample.Call(uintptr(unsafe.Pointer(&samp)))
	if int32(hr) < 0 {
		comRelease(buf)
		return false, hrErr("MFCreateSample(in)", int32(hr))
	}
	comCall(samp, 42, comAddr(buf))
	comRelease(buf)

	frameDur := int64(10_000_000 / max(e.fps, 1))
	comCall(samp, 36, uintptr(captureTSMs*10_000)) // SetSampleTime (100ns units)
	comCall(samp, 38, uintptr(frameDur))           // SetSampleDuration
	r := int32(comCall(e.mft, 24, 0, comAddr(samp), 0)) // ProcessInput
	comRelease(samp)
	if r < 0 {
		return false, hrErr("ProcessInput", r)
	}
	e.frameIdx++
	if e.isAsync {
		e.needInput--
	}

	// Low-latency GPU encode finishes in ~1-2ms; poll briefly so the frame
	// reaches WebRTC immediately instead of waiting for the next frame tick.
	got := false
	wrap := func(fr *Frame) {
		got = true
		emit(fr)
	}
	for tries := 0; tries < 24; tries++ {
		if err := e.drainOutput(wrap); err != nil {
			return true, err
		}
		if got {
			break
		}
		time.Sleep(500 * time.Microsecond)
	}
	return true, nil
}

// probeNative tests whether this Windows PC supports the in-process DXGI +
// D3D11 VideoProcessor + hardware H.264 MFT zero-copy pipeline. Returns the
// detected native encoder ID (native_nvenc / native_amf / native_qsv /
// native_mf) or "" when unavailable (caller falls back to ffmpeg).
func probeNative(_ context.Context, logf func(string, ...any)) string {
	done := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		if !serviceChild {
			defer runtime.UnlockOSThread()
		}
		procCoInitializeEx.Call(0, coinitMultithreaded)
		defer procCoUninitialize.Call()

		hub, err := startNativeHub(nil)
		if err != nil {
			if logf != nil {
				logf("native capture unavailable: %v", err)
			}
			done <- ""
			return
		}
		defer hub.Close()

		enc, err := newNativeEncoder(hub, Profile{Name: "probe", Width: 640, FPS: 30, Kbps: 1000}, "")
		if err != nil {
			if logf != nil {
				logf("native hardware encoder unavailable: %v", err)
			}
			done <- ""
			return
		}
		gotFrame := false
		for tries := 0; tries < 10 && !gotFrame; tries++ {
			_, serr := enc.step(false, int64(tries*33), func(fr *Frame) {
				if fr != nil && len(fr.Data) > 0 {
					gotFrame = true
				}
			})
			if serr != nil {
				if logf != nil {
					logf("native hardware encoder probe frame failed: %v", serr)
				}
				enc.Close()
				done <- ""
				return
			}
			if !gotFrame {
				time.Sleep(10 * time.Millisecond)
			}
		}
		id, name := enc.encID, enc.friendlyName
		enc.Close()
		if !gotFrame {
			if logf != nil {
				logf("native hardware encoder produced no probe frame (%s)", name)
			}
			done <- ""
			return
		}
		if logf != nil {
			logf("native encoder %s (%q) works", id, name)
		}
		done <- id
	}()
	return <-done
}

// nativeLive handles hot runtime control commands for a running encodeNative.
type nativeLive struct {
	reconfCh chan Profile
	keyCh    chan struct{}
}

func (l *nativeLive) ApplyProfile(p Profile) bool {
	select {
	case l.reconfCh <- p:
	default:
		select {
		case <-l.reconfCh:
		default:
		}
		select {
		case l.reconfCh <- p:
		default:
		}
	}
	return true
}

func (l *nativeLive) RequestKeyFrame() {
	select {
	case l.keyCh <- struct{}{}:
	default:
	}
}

// encodeNative runs one in-process zero-copy GPU capture/encode session for s.
// It supports zero-restart hot bitrate/FPS updates, instant PLI/switch IDR
// keyframes, in-process resolution switching, and clean teardown when idle.
func (s *Stream) encodeNative() (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	live := &nativeLive{
		reconfCh: make(chan Profile, 1),
		keyCh:    make(chan struct{}, 1),
	}
	s.mu.Lock()
	curProf := s.currentLocked()
	s.stop, s.live, s.reconf = cancel, live, false
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stop = nil
		if s.live == live {
			s.live = nil
		}
		s.mu.Unlock()
	}()

	gen := deskGen.Load()
	hub, err := s.a.acquireNativeHub()
	if err != nil {
		return 0, err
	}
	defer s.a.releaseNativeHub(hub)

	type result struct {
		n   int
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		procCoInitializeEx.Call(0, coinitMultithreaded)
		defer procCoUninitialize.Call()

		prefer := ""
		if isNativeEncoder(s.a.encoder) {
			prefer = s.a.encoder
		}
		enc, err := newNativeEncoder(hub, curProf, prefer)
		if err != nil {
			resCh <- result{0, err}
			return
		}
		defer enc.Close()

		started := time.Now()
		s.mu.Lock()
		s.adapt.started(started)
		if s.net != nil {
			s.net.started(started)
		}
		s.mu.Unlock()

		meter := &lagMeter{start: started}
		tick := started.Add(time.Second)
		n := 0
		var switched atomic.Bool

		// Watch idle timeout (5s) and Windows desktop switches (Winlogon/UAC).
		go func() {
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			idleTicks := 0
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if deskGen.Load() != gen {
						switched.Store(true)
						cancel()
						return
					}
					if s.idle() {
						idleTicks++
						if idleTicks >= 20 { // 5 s
							cancel()
							return
						}
					} else {
						idleTicks = 0
					}
				}
			}
		}()

		curFPS := max(curProf.FPS, 5)
		curWidth := curProf.Width
		pacer := time.NewTicker(time.Second / time.Duration(curFPS))
		defer pacer.Stop()

		applyHot := func(next Profile) error {
			now := time.Now()
			nextFPS := max(next.FPS, 5)
			nextKbps := max(next.Kbps, 100)
			newDstW, _ := calcOutputSize(enc.srcW, enc.srcH, next.Width)
			if newDstW != enc.dstW {
				s.a.logf("%s: in-process resize -> %dpx %dfps %dkbps", s.profile.Name, next.Width, nextFPS, nextKbps)
				if err := enc.reconfigureSize(next); err != nil {
					return err
				}
				curWidth = next.Width
				if nextFPS != curFPS {
					curFPS = nextFPS
					pacer.Reset(time.Second / time.Duration(curFPS))
				}
			} else {
				changed := false
				if nextKbps != enc.kbps {
					if !enc.setBitrate(nextKbps) {
						if err := enc.reconfigureSize(next); err != nil {
							return err
						}
					}
					changed = true
				}
				if nextFPS != curFPS {
					curFPS = nextFPS
					enc.fps = curFPS
					pacer.Reset(time.Second / time.Duration(curFPS))
					changed = true
				}
				enc.maxW = next.Width
				curWidth = next.Width
				if changed {
					s.a.logf("%s: hot quality update -> %dpx %dfps %dkbps (no restart)", s.profile.Name, curWidth, curFPS, nextKbps)
				}
			}
			s.mu.Lock()
			s.adapt.started(now)
			if s.net != nil {
				s.net.started(now)
			}
			s.mu.Unlock()
			return nil
		}

		emit := func(fr *Frame) {
			n++
			if n == 1 {
				s.a.setSource(nativeSource)
			}
			now := time.Now()
			meter.frame(now, fr.TS)
			s.deliver(fr)
		}

		for {
			select {
			case <-ctx.Done():
				var outErr error
				if switched.Load() || deskGen.Load() != gen {
					outErr = errDesk
				}
				resCh <- result{n, outErr}
				return
			case next := <-live.reconfCh:
				if err := applyHot(next); err != nil {
					resCh <- result{n, err}
					return
				}
			case <-live.keyCh:
				enc.forceKeyFrame()
			case <-pacer.C:
				select {
				case next := <-live.reconfCh:
					if err := applyHot(next); err != nil {
						resCh <- result{n, err}
						return
					}
				default:
				}
				select {
				case <-live.keyCh:
					enc.forceKeyFrame()
				default:
				}

				tsMs := time.Since(started).Milliseconds()
				_, err := enc.step(!s.profile.NoMouse, tsMs, emit)
				if err != nil {
					if switched.Load() || deskGen.Load() != gen || errors.Is(err, errNativeAccessLost) {
						resCh <- result{n, errDesk}
						return
					}
					resCh <- result{n, err}
					return
				}

				now := time.Now()
				for now.After(tick) {
					frames, lag := meter.second()
					tick = tick.Add(time.Second)
					s.mu.Lock()
					adaptChanged := s.adapt.tick(tick, frames, lag)
					if s.net != nil && s.net.tick(tick) {
						adaptChanged = true
					}
					var next Profile
					if adaptChanged {
						next = s.currentLocked()
					}
					s.mu.Unlock()
					if adaptChanged {
						if err := applyHot(next); err != nil {
							resCh <- result{n, err}
							return
						}
					}
				}
			}
		}
	}()

	res := <-resCh
	if res.err != nil && strings.Contains(res.err.Error(), "desktop switched") {
		return res.n, errDesk
	}
	return res.n, res.err
}
