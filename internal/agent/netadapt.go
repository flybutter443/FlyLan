package agent

import (
	"time"

	"github.com/pion/rtcp"
)

// Network adaptation for outside viewers (0.7.0). A LAN never runs out of
// bandwidth, the internet does: a relayed picture shares the center's
// uplink (and the relay's cap), a viewer may sit on mobile data. The
// outside profiles therefore also watch what the viewers report — packet
// loss in their RTCP receiver reports, and the page's own "slow" note when
// its jitter buffer keeps growing — and step down the bitrate (then the
// size and frame rate) when the path cannot carry it, and slowly back up.

const (
	netLossBad   = 0.03 // a report with this much loss is a bad second
	netLossHeavy = 0.15 // bad seconds this lossy (on average) drop two steps at once
	netBadSecs   = 2
	// After an ffmpeg (re)start: the first reports still describe the old
	// rate, and the new stream opens with a keyframe burst.
	netWarmup  = 3 * time.Second
	netUpFirst = 20 * time.Second
	netUpMax   = 5 * time.Minute
	netHold    = 15 * time.Second // a step up that goes bad this soon failed
)

// netLadder lists the levels of an outside profile, best first.
// Step 1 reduces bitrate at native resolution and FPS first so the in-process
// hardware encoder can adapt instantaneously via ICodecAPI without resizing.
func netLadder(p Profile) []Profile {
	type f struct{ kbps, width, fps float64 }
	steps := []f{{1, 1, 1}, {.65, 1, 1}, {.42, .67, .84}, {.28, .67, .67}, {.18, .5, .5}, {.12, .5, .34}}
	out := make([]Profile, 0, len(steps))
	for _, st := range steps {
		q := p
		q.Kbps = max(80, int(float64(p.Kbps)*st.kbps))
		q.Width = max(320, int(float64(p.Width)*st.width)/2*2)
		q.FPS = max(5, int(float64(p.FPS)*st.fps+0.5))
		if n := len(out); n > 0 && out[n-1] == q {
			continue
		}
		out = append(out, q)
	}
	return out
}

// netAdapt is an outside stream's place on its network ladder. Guarded by
// Stream.mu.
type netAdapt struct {
	steps   []Profile
	level   int
	worst   float64 // worst loss reported this second
	reports int
	bad     int
	badLoss float64   // loss summed over the bad seconds
	since   time.Time // when the current level started
	upAt    time.Time
	upWait  time.Duration
	tryUp   bool
}

func newNetAdapt(p Profile) *netAdapt { return &netAdapt{steps: netLadder(p), upWait: netUpFirst} }

func (n *netAdapt) profile() Profile { return n.steps[n.level] }

func (n *netAdapt) started(now time.Time) {
	n.since, n.worst, n.reports, n.bad, n.badLoss = now, 0, 0, 0, 0
}

// report takes one viewer's loss fraction (0..1).
func (n *netAdapt) report(loss float64) {
	n.reports++
	if loss > n.worst {
		n.worst = loss
	}
}

// tick closes one second and says whether the level changed.
func (n *netAdapt) tick(now time.Time) bool {
	worst, reports := n.worst, n.reports
	n.worst, n.reports = 0, 0
	if now.Sub(n.since) < netWarmup {
		return false
	}
	if reports > 0 && worst >= netLossBad {
		n.bad++
		n.badLoss += worst
	} else if reports > 0 {
		n.bad, n.badLoss = 0, 0
		if n.tryUp && now.Sub(n.since) >= netHold {
			n.tryUp, n.upWait = false, netUpFirst
			if n.level > 0 {
				n.upAt = now.Add(n.upWait)
			}
		}
	}
	switch {
	case n.bad >= netBadSecs && n.level+1 < len(n.steps):
		heavy := n.badLoss/float64(n.bad) >= netLossHeavy
		if n.tryUp && now.Sub(n.since) < netHold {
			n.upWait = min(n.upWait*2, netUpMax)
		}
		n.tryUp = false
		step := 1
		if heavy {
			step = 2
		}
		n.level = min(n.level+step, len(n.steps)-1)
		n.bad, n.badLoss = 0, 0
		n.upAt = now.Add(n.upWait)
		return true
	case n.level > 0 && n.bad == 0 && reports > 0 && !n.upAt.IsZero() && !now.Before(n.upAt):
		// Only on a clean report: a quiet second says nothing about the path.
		n.level--
		n.tryUp = true
		n.upAt = time.Time{}
		return true
	}
	return false
}

// limit caps p (the encoder ladder's choice) to the network level.
func (n *netAdapt) limit(p Profile) Profile {
	q := n.profile()
	p.Width, p.FPS, p.Kbps = min(p.Width, q.Width), min(p.FPS, q.FPS), min(p.Kbps, q.Kbps)
	return p
}

// rtcpLoss reads the loss fraction from a compound RTCP packet's receiver
// reports (the browser's view of our video).
func rtcpLoss(b []byte) (float64, bool) {
	loss, hasLoss, _ := parseRTCP(b)
	return loss, hasLoss
}

// parseRTCP inspects a compound RTCP packet from a viewer for packet loss
// reports (RR/SR) and instant keyframe requests (PLI/FIR).
func parseRTCP(b []byte) (loss float64, hasLoss bool, wantKey bool) {
	pkts, err := rtcp.Unmarshal(b)
	if err != nil {
		return 0, false, false
	}
	for _, p := range pkts {
		var reps []rtcp.ReceptionReport
		switch r := p.(type) {
		case *rtcp.ReceiverReport:
			reps = r.Reports
		case *rtcp.SenderReport:
			reps = r.Reports
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			wantKey = true
		}
		for _, rr := range reps {
			hasLoss = true
			if f := float64(rr.FractionLost) / 256; f > loss {
				loss = f
			}
		}
	}
	return loss, hasLoss, wantKey
}
