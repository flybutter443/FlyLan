package agent

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestNetLadder(t *testing.T) {
	high := netLadder(DefaultWANHigh)
	if high[0] != DefaultWANHigh || len(high) < 5 {
		t.Fatalf("high ladder %v", high)
	}
	for i := 1; i < len(high); i++ {
		a, b := high[i-1], high[i]
		if b.Kbps >= a.Kbps || b.Width > a.Width || b.FPS > a.FPS {
			t.Fatalf("step %d does not go down: %v → %v", i, a, b)
		}
	}
	low := netLadder(DefaultWANLow)
	last := low[len(low)-1]
	if last.Width < 320 || last.FPS < 5 || last.Kbps < 80 {
		t.Fatalf("low ladder floor %v", last)
	}
}

func TestNetAdapt(t *testing.T) {
	n := newNetAdapt(DefaultWANHigh)
	t0 := time.Unix(1000, 0)
	n.started(t0)
	sec := func(i int, loss ...float64) bool {
		for _, l := range loss {
			n.report(l)
		}
		return n.tick(t0.Add(time.Duration(i) * time.Second))
	}
	// Warm-up: loss right after a start is ignored.
	if sec(1, 0.5) || sec(2, 0.5) {
		t.Fatal("stepped down in warm-up")
	}
	// One bad second is not enough, two are; even a heavy one alone is not.
	if sec(3, 0.5) {
		t.Fatal("one heavy second stepped down")
	}
	n.started(t0)
	if sec(3, 0.05) || !sec(4, 0.05) || n.level != 1 {
		t.Fatalf("level %d after two bad seconds", n.level)
	}
	// Two heavy seconds drop two steps at once.
	n.started(t0.Add(5 * time.Second))
	if sec(8, 0.3) || !sec(9, 0.3) || n.level != 3 {
		t.Fatalf("level %d after heavy loss", n.level)
	}
	// Seconds without reports change nothing; clean ones go back up after netUpFirst.
	n.started(t0.Add(9 * time.Second))
	for i := 12; i < 12+int(netUpFirst/time.Second); i++ {
		if sec(i) {
			t.Fatalf("moved without reports at %d", i)
		}
	}
	up := false
	for i := 40; i < 80 && !up; i++ {
		up = sec(i, 0)
	}
	if !up || n.level != 2 || !n.tryUp {
		t.Fatalf("no step up: level %d", n.level)
	}
	// A step up that fails at once doubles the wait.
	n.started(t0.Add(80 * time.Second))
	if sec(84, 0.05) || !sec(85, 0.05) || n.level != 3 || n.upWait != 2*netUpFirst {
		t.Fatalf("failed try: level %d wait %v", n.level, n.upWait)
	}
	// limit takes the smaller of both ladders.
	p := n.limit(Profile{Width: 1280, FPS: 60, Kbps: 9000})
	q := n.profile()
	if p.Width != min(1280, q.Width) || p.FPS != q.FPS || p.Kbps != q.Kbps {
		t.Fatalf("limit %v with %v", p, q)
	}
}

func TestRTCPLoss(t *testing.T) {
	b, _ := rtcp.Marshal([]rtcp.Packet{
		&rtcp.ReceiverReport{SSRC: 1, Reports: []rtcp.ReceptionReport{{SSRC: 2, FractionLost: 64}}},
		&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2},
	})
	if loss, ok := rtcpLoss(b); !ok || loss != 0.25 {
		t.Fatalf("loss %v %v", loss, ok)
	}
	b, _ = rtcp.Marshal([]rtcp.Packet{&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2}})
	if _, ok := rtcpLoss(b); ok {
		t.Fatal("no report, no loss")
	}
	if _, ok := rtcpLoss([]byte{1, 2}); ok {
		t.Fatal("garbage")
	}
}
