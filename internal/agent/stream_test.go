package agent

import (
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type captureRTPWriter struct {
	packets []*rtp.Packet
}

func (w *captureRTPWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	hdr := *header
	cp := append([]byte(nil), payload...)
	w.packets = append(w.packets, &rtp.Packet{Header: hdr, Payload: cp})
	return len(payload), nil
}

func (w *captureRTPWriter) Write(b []byte) (int, error) {
	var p rtp.Packet
	if err := p.Unmarshal(b); err != nil {
		return 0, err
	}
	w.packets = append(w.packets, &p)
	return len(b), nil
}

type fakeTrackContext struct {
	id     string
	params webrtc.RTPParameters
	ssrc   webrtc.SSRC
	writer *captureRTPWriter
}

func (c *fakeTrackContext) CodecParameters() []webrtc.RTPCodecParameters { return c.params.Codecs }
func (c *fakeTrackContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter {
	return c.params.HeaderExtensions
}
func (c *fakeTrackContext) SSRC() webrtc.SSRC                         { return c.ssrc }
func (c *fakeTrackContext) SSRCRetransmission() webrtc.SSRC           { return 0 }
func (c *fakeTrackContext) SSRCForwardErrorCorrection() webrtc.SSRC   { return 0 }
func (c *fakeTrackContext) WriteStream() webrtc.TrackLocalWriter      { return c.writer }
func (c *fakeTrackContext) ID() string                          { return c.id }
func (c *fakeTrackContext) RTCPReader() interceptor.RTCPReader  { return nil }

func TestWriteSampleAtAdvancesRTPTimestampAcrossPause(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}, "video", "screen")
	if err != nil {
		t.Fatal(err)
	}
	w := &captureRTPWriter{}
	ctx := &fakeTrackContext{
		id:   "test-pc",
		ssrc: 0x12345678,
		params: webrtc.RTPParameters{
			Codecs: []webrtc.RTPCodecParameters{{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
					SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
				},
				PayloadType: 96,
			}},
		},
		writer: w,
	}
	if _, err := track.Bind(ctx); err != nil {
		t.Fatal(err)
	}

	// Minimal H.264 Annex B IDR NAL so H264Payloader emits 1 RTP packet per frame.
	nal := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84, 0x21, 0xa0}
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var last time.Time

	steps := []struct {
		at       time.Time
		wantDiff uint32 // expected RTP ticks since frame 0
		tol      uint32
	}{
		{t0, 0, 0},
		{t0.Add(33 * time.Millisecond), 33 * 90, 2},
		// Simulate 30 seconds paused with q:"off" while controlling another PC.
		{t0.Add(30*time.Second + 33*time.Millisecond), 30033 * 90, 2},
		// Next frame at 60fps (+17ms) must NOT jump by +200ms.
		{t0.Add(30*time.Second + 50*time.Millisecond), 30050 * 90, 2},
		// Sub-millisecond switch burst advances by 1ms, then next frame catches up cleanly.
		{t0.Add(30*time.Second + 50*time.Millisecond + 200*time.Microsecond), 30051 * 90, 2},
		{t0.Add(30*time.Second + 67*time.Millisecond), 30067 * 90, 2},
		// Multi-hour pause uses chunked SkipSamples without overflowing uint32.
		{t0.Add(2*time.Hour + 30*time.Second + 67*time.Millisecond), uint32(7230067) * 90, 5},
	}

	var baseTS uint32
	for i, st := range steps {
		before := len(w.packets)
		if err := writeSampleAt(track, st.at, &last, nal); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if len(w.packets) != before+1 {
			t.Fatalf("step %d: emitted %d packets, want 1", i, len(w.packets)-before)
		}
		ts := w.packets[before].Timestamp
		if i == 0 {
			baseTS = ts
			continue
		}
		gotDiff := ts - baseTS
		delta := int64(gotDiff) - int64(st.wantDiff)
		if delta < 0 {
			delta = -delta
		}
		if uint32(delta) > st.tol {
			t.Fatalf("step %d (%v): RTP delta = %d ticks (%.2f ms), want %d ticks (%.2f ms)",
				i, st.at.Sub(t0), gotDiff, float64(gotDiff)/90, st.wantDiff, float64(st.wantDiff)/90)
		}
	}
}

func TestSwitchRemovesSupersededPendingStream(t *testing.T) {
	a := &Agent{encoder: "libx264", logf: func(string, ...any) {}}
	low := newStream(a, Profile{Name: "low", Width: 960, FPS: 30, Kbps: 2000})
	high := newStream(a, Profile{Name: "high", Width: 1920, FPS: 60, Kbps: 8000})
	ctl := newStream(a, Profile{Name: "ctl", Width: 1920, FPS: 60, Kbps: 8000, NoMouse: true})
	// Mark running=true so add() does not spawn real encoders in this state-machine test.
	low.running, high.running, ctl.running = true, true, true

	// Case 1: freshly resumed from pause (cur == nil), rapid low -> high -> ctl.
	sub := &Sub{}
	low.Switch(sub)
	high.Switch(sub)
	ctl.Switch(sub)

	if !low.idle() {
		t.Fatal("low still holds sub after superseded by high")
	}
	if !high.idle() {
		t.Fatal("high still holds sub after superseded by ctl")
	}
	if ctl.idle() {
		t.Fatal("ctl missing sub")
	}

	// Case 2: already streaming on cur=low, rapid high -> ctl keeps low until
	// ctl delivers a keyframe, but drops high immediately.
	sub2 := &Sub{cur: low}
	low.subs[sub2] = struct{}{}
	high.Switch(sub2)
	ctl.Switch(sub2)

	if low.idle() {
		t.Fatal("current stream low was dropped before ctl took over")
	}
	if !high.idle() {
		t.Fatal("pending stream high was not dropped when superseded by ctl")
	}
	if ctl.idle() {
		t.Fatal("ctl missing sub2")
	}
}
