package agent

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/pion/rtcp"
)

func TestClassifyMFTEncoder(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"NVIDIA H.264 Encoder MFT", "native_nvenc"},
		{"AMD H.264 Hardware MFT Encoder", "native_amf"},
		{"AMDh264Encoder", "native_amf"},
		{"Intel® Quick Sync Video H.264 Encoder MFT", "native_qsv"},
		{"Generic Hardware H264 MFT", "native_mf"},
	}
	for _, c := range cases {
		if got := classifyMFTEncoder(c.name); got != c.want {
			t.Errorf("classifyMFTEncoder(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCalcOutputSize(t *testing.T) {
	cases := []struct {
		sw, sh, maxW int
		dw, dh       int
	}{
		{1920, 1080, 1920, 1920, 1080},
		{1920, 1080, 960, 960, 540},
		{1920, 1080, 3840, 1920, 1080}, // never upscale
		{2560, 1440, 1920, 1920, 1080},
		{1366, 768, 960, 960, 538}, // even height
		{1920, 1080, 961, 960, 540},
	}
	for _, c := range cases {
		dw, dh := calcOutputSize(c.sw, c.sh, c.maxW)
		if dw != c.dw || dh != c.dh {
			t.Errorf("calcOutputSize(%d,%d,%d) = (%d,%d), want (%d,%d)", c.sw, c.sh, c.maxW, dw, dh, c.dw, c.dh)
		}
		if dw%2 != 0 || dh%2 != 0 {
			t.Errorf("odd dimension (%d,%d)", dw, dh)
		}
	}
}

func TestAnnexBParser(t *testing.T) {
	// Baseline 128x96 SPS + PPS + AUD + IDR + P-slice.
	aud := []byte{0x09, 0x10}
	sps := []byte{0x67, 0x42, 0x00, 0x0a, 0xf8, 0x41, 0xa2}
	pps := []byte{0x68, 0xce, 0x38, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	pslice := []byte{0x41, 0x9a, 0x01, 0x02}

	join := func(sc []byte, nals ...[]byte) []byte {
		var b bytes.Buffer
		for _, n := range nals {
			b.Write(sc)
			b.Write(n)
		}
		return b.Bytes()
	}

	var p annexBParser
	// Frame 0: AUD + SPS + PPS + IDR (3-byte start codes) -> AUD stripped, key=true, dims extracted.
	f0 := p.Parse(join([]byte{0, 0, 1}, aud, sps, pps, idr), 0, false)
	if f0 == nil || !f0.Key || f0.Width != 128 || f0.Height != 96 {
		t.Fatalf("frame 0 = %+v", f0)
	}
	nals0 := splitAnnexB(f0.Data)
	if len(nals0) != 3 || nals0[0][0]&0x1f != 7 || nals0[1][0]&0x1f != 8 || nals0[2][0]&0x1f != 5 {
		t.Fatalf("frame 0 nals unexpected: count=%d", len(nals0))
	}

	// Frame 1: P-slice only -> key=false, no SPS/PPS prepended.
	f1 := p.Parse(join([]byte{0, 0, 0, 1}, aud, pslice), 16, false)
	if f1 == nil || f1.Key || f1.TS != 16 {
		t.Fatalf("frame 1 = %+v", f1)
	}
	nals1 := splitAnnexB(f1.Data)
	if len(nals1) != 1 || nals1[0][0]&0x1f != 1 {
		t.Fatalf("frame 1 nals unexpected: count=%d", len(nals1))
	}

	// Frame 2: Subsequent forced IDR emitted WITHOUT SPS/PPS -> cached SPS+PPS injected!
	f2 := p.Parse(join([]byte{0, 0, 0, 1}, idr), 33, true)
	if f2 == nil || !f2.Key {
		t.Fatalf("frame 2 = %+v", f2)
	}
	nals2 := splitAnnexB(f2.Data)
	if len(nals2) != 3 || nals2[0][0]&0x1f != 7 || nals2[1][0]&0x1f != 8 || nals2[2][0]&0x1f != 5 {
		t.Fatalf("frame 2 did not inject cached SPS/PPS: count=%d", len(nals2))
	}
}

func TestParseRTCPPLIAndFIR(t *testing.T) {
	b, _ := rtcp.Marshal([]rtcp.Packet{
		&rtcp.ReceiverReport{SSRC: 1, Reports: []rtcp.ReceptionReport{{SSRC: 2, FractionLost: 32}}},
		&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2},
	})
	loss, hasLoss, wantKey := parseRTCP(b)
	if !hasLoss || loss != 0.125 || !wantKey {
		t.Fatalf("RR+PLI = (%v, %v, %v)", loss, hasLoss, wantKey)
	}

	b, _ = rtcp.Marshal([]rtcp.Packet{
		&rtcp.FullIntraRequest{SenderSSRC: 1, MediaSSRC: 2, FIR: []rtcp.FIREntry{{SSRC: 2, SequenceNumber: 1}}},
	})
	_, hasLoss, wantKey = parseRTCP(b)
	if hasLoss || !wantKey {
		t.Fatalf("FIR = (hasLoss=%v, wantKey=%v)", hasLoss, wantKey)
	}

	b, _ = rtcp.Marshal([]rtcp.Packet{
		&rtcp.ReceiverReport{SSRC: 1, Reports: []rtcp.ReceptionReport{{SSRC: 2, FractionLost: 0}}},
	})
	loss, hasLoss, wantKey = parseRTCP(b)
	if !hasLoss || loss != 0 || wantKey {
		t.Fatalf("RR only = (%v, %v, %v)", loss, hasLoss, wantKey)
	}
}

type fakeLive struct {
	applied []Profile
	keys    int
}

func (f *fakeLive) ApplyProfile(p Profile) bool {
	f.applied = append(f.applied, p)
	return true
}
func (f *fakeLive) RequestKeyFrame() { f.keys++ }

func TestStreamHotControlsAndSwitchKeyFrame(t *testing.T) {
	p, _ := ParseProfile("high", "1920x60x8000")
	a := &Agent{encoder: "native_nvenc", logf: t.Logf}
	s := newStream(a, p)

	cancelled := false
	fl := &fakeLive{}
	s.mu.Lock()
	s.running = true
	s.live = fl
	s.stop = func() { cancelled = true }
	s.mu.Unlock()

	// Switching a subscriber onto an active native stream immediately requests an IDR.
	sub := &Sub{}
	s.Switch(sub)
	if fl.keys != 1 {
		t.Fatalf("Switch keyframe requests = %d, want 1", fl.keys)
	}
	sub.requestKeyFrame()
	if fl.keys != 2 {
		t.Fatalf("Sub.requestKeyFrame count = %d, want 2", fl.keys)
	}

	// setProfile applies hot via liveControls WITHOUT cancelling stop!
	p2 := Profile{Width: 1920, FPS: 30, Kbps: 3000}
	if !s.setProfile(p2) {
		t.Fatal("setProfile returned false")
	}
	if cancelled {
		t.Fatal("setProfile cancelled running native stream instead of applying hot")
	}
	if len(fl.applied) != 1 || fl.applied[0].Kbps != 3000 || fl.applied[0].FPS != 30 {
		t.Fatalf("hot applied = %+v", fl.applied)
	}
}

func TestDefaultSourcesForNative(t *testing.T) {
	if runtime.GOOS == "windows" {
		got := strings.Join(defaultSourcesFor("native_nvenc"), ",")
		want := "dxgi_native,ddagrab_gpu,ddagrab,gdigrab"
		if got != want {
			t.Fatalf("defaultSourcesFor(native_nvenc) = %q, want %q", got, want)
		}
	}
}
