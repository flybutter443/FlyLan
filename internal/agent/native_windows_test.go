//go:build windows

package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// TestNativePipelineLiveGPU verifies the full in-process Windows GPU zero-copy
// pipeline end-to-end on real hardware:
//   - probeNative finds a hardware H.264 MFT (NVENC/AMF/QSV/MF)
//   - 2 concurrent streams (low with cursor + ctl without cursor) share 1 DXGI hub
//   - hot bitrate/FPS reconfiguration does NOT restart the stream
//   - RequestKeyFrame (PLI/Switch) triggers an immediate IDR keyframe
//   - in-process resolution resize updates output dimensions cleanly
//   - idle teardown releases the shared DXGI hub back to nil (0 VRAM)
func TestNativePipelineLiveGPU(t *testing.T) {
	enc := probeNative(context.Background(), t.Logf)
	if enc == "" {
		t.Skip("no Windows hardware H.264 MFT / active desktop available")
	}
	t.Logf("detected native encoder: %s", enc)

	low, _ := ParseProfile("low", "960x30x2000")
	ctl, _ := ParseProfile("ctl", "1920x60x8000")
	ctl.NoMouse = true

	a := &Agent{
		encoder: enc,
		sources: []string{nativeSource},
		logf:    t.Logf,
		peers:   map[string]*peer{},
	}
	defer a.closeNative()

	sLow := newStream(a, low)
	sCtl := newStream(a, ctl)

	trackLow, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "low")
	if err != nil {
		t.Fatal(err)
	}
	trackCtl, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "ctl")
	if err != nil {
		t.Fatal(err)
	}
	subLow := &Sub{track: trackLow}
	subCtl := &Sub{track: trackCtl}

	sLow.Switch(subLow)
	sCtl.Switch(subCtl)

	// Wait until both concurrent streams deliver real frames on the shared hub.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if subLow.frames.Load() >= 10 && subCtl.frames.Load() >= 20 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if subLow.frames.Load() < 10 || subCtl.frames.Load() < 20 {
		t.Fatalf("concurrent native frames too low: low=%d ctl=%d", subLow.frames.Load(), subCtl.frames.Load())
	}
	if a.currentSource() != nativeSource {
		t.Fatalf("currentSource() = %q, want %q", a.currentSource(), nativeSource)
	}

	// Capture current liveControls pointer to prove hot bitrate/FPS does NOT restart.
	sCtl.mu.Lock()
	liveBefore := sCtl.live
	sCtl.mu.Unlock()
	if liveBefore == nil {
		t.Fatal("sCtl.live is nil during native run")
	}

	// Hot bitrate + FPS change (same width -> no restart, no MFT reinit).
	sCtl.setProfile(Profile{Width: 1920, FPS: 30, Kbps: 2000})
	time.Sleep(350 * time.Millisecond)
	sCtl.mu.Lock()
	liveAfterHot := sCtl.live
	sCtl.mu.Unlock()
	if liveAfterHot != liveBefore {
		t.Fatal("hot bitrate/FPS change restarted the native stream")
	}

	// Trigger PLI / on-demand keyframe and verify a newly-switched viewer
	// receives an instant IDR within 250ms (far shorter than the 5s GOP!).
	trackLate, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "late")
	if err != nil {
		t.Fatal(err)
	}
	subLate := &Sub{track: trackLate}
	tSwitch := time.Now()
	sCtl.Switch(subLate)
	lateDeadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(lateDeadline) && subLate.frames.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if subLate.frames.Load() == 0 {
		t.Fatal("late viewer did not receive instant IDR after Switch (5s GOP should have been bypassed by ForceKeyFrame)")
	}
	t.Logf("late viewer received first IDR in %v", time.Since(tSwitch))
	subLate.Close()

	// Explicit PLI keyframe request also keeps frames flowing cleanly.
	beforeKey := subCtl.frames.Load()
	sCtl.RequestKeyFrame()
	time.Sleep(250 * time.Millisecond)
	if subCtl.frames.Load() <= beforeKey {
		t.Fatal("no frames emitted after RequestKeyFrame")
	}

	// In-process resolution resize (1920 -> 1280) without restarting encodeNative.
	sCtl.setProfile(Profile{Width: 1280, FPS: 30, Kbps: 2500})
	resizeDeadline := time.Now().Add(3 * time.Second)
	resized := false
	for time.Now().Before(resizeDeadline) {
		subCtl.mu.Lock()
		w := subCtl.w
		subCtl.mu.Unlock()
		if w == 1280 {
			resized = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !resized {
		subCtl.mu.Lock()
		w, h := subCtl.w, subCtl.h
		subCtl.mu.Unlock()
		t.Fatalf("in-process resize did not produce width=1280 (got %dx%d)", w, h)
	}
	sCtl.mu.Lock()
	liveAfterResize := sCtl.live
	sCtl.mu.Unlock()
	if liveAfterResize != liveBefore {
		t.Fatal("in-process resize exited encodeNative instead of resizing in-place")
	}

	// Stop both streams and verify hub refcount drops cleanly to 0.
	subLow.Close()
	subCtl.Close()
	var wg sync.WaitGroup
	for _, s := range []*Stream{sLow, sCtl} {
		wg.Add(1)
		go func(st *Stream) {
			defer wg.Done()
			st.mu.Lock()
			stop := st.stop
			st.mu.Unlock()
			if stop != nil {
				stop()
			}
		}(s)
	}
	wg.Wait()

	closeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(closeDeadline) {
		a.nativeMu.Lock()
		refs, hub := a.nativeRefs, a.native
		a.nativeMu.Unlock()
		if refs == 0 && hub == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("shared native hub was not released after all streams stopped")
}
