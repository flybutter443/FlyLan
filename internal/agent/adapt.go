package agent

import (
	"math"
	"time"
)

// Adaptive quality. A PC without a hardware encoder (libx264 on the CPU)
// often cannot encode 1080p60: frames then wait in front of the encoder and
// the picture lags behind. Each stream therefore watches two things per
// second — how many frames come out, and how old they are when they do
// (FLV timestamps are capture times) — and when the encoder stays behind
// for a few seconds it restarts ffmpeg one step down the ladder (fewer
// frames first, then a smaller picture). Every few minutes it tries one
// step up again; a step that does not hold makes the next try wait longer.

const (
	adaptWarmup    = 3 * time.Second  // ignore ffmpeg's start-up
	adaptBadSecs   = 3                // seconds in a row behind → step down
	adaptLagBehind = 40               // ms of queueing that means "behind"
	adaptFPSShare  = 0.85             // below this share of the target fps and queueing → behind
	adaptFPSLow    = 0.6              // below this share → behind even without queueing
	adaptUpFirst   = 45 * time.Second // first try to step back up
	adaptUpMax     = 10 * time.Minute // longest wait between tries
	adaptHold      = 20 * time.Second // a step up that falls behind this soon failed
)

// ladder lists the profiles a stream may use, best first. The first entry
// is the configured profile. For remote desktop clarity, keep native width
// down to 30 fps before scaling resolution down.
func ladder(p Profile) []Profile {
	steps := [][2]int{
		{p.Width, p.FPS},
		{p.Width, min(p.FPS, 40)},
		{p.Width, min(p.FPS, 30)},
		{min(p.Width, 1600), min(p.FPS, 30)},
		{min(p.Width, 1280), min(p.FPS, 30)},
		{min(p.Width, 960), min(p.FPS, 20)},
		{min(p.Width, 640), min(p.FPS, 15)},
	}
	var out []Profile
	for _, st := range steps {
		if n := len(out); n > 0 && out[n-1].Width == st[0] && out[n-1].FPS == st[1] {
			continue
		}
		q := p
		q.Width, q.FPS = st[0], st[1]
		if len(out) > 0 {
			// Fewer pixels need fewer bits, but keep at least half the bitrate
			// so text and UI stay sharp when CPU encoding steps down.
			cost := float64(q.Width*q.Width*q.FPS) / float64(p.Width*p.Width*p.FPS)
			q.Kbps = int(float64(p.Kbps) * math.Max(0.5, math.Sqrt(cost)))
		}
		out = append(out, q)
	}
	return out
}

// lagMeter turns frame timestamps into "how far behind capture are we".
// The fastest frame seen so far is taken as zero, so the value is the
// queueing on top of a single frame's encode time.
type lagMeter struct {
	start  time.Time
	base   float64 // smallest (arrival − timestamp) seen, ms
	have   bool
	frames int     // this second
	lagSum float64 // this second
}

func (m *lagMeter) frame(now time.Time, ts int64) {
	off := float64(now.Sub(m.start).Microseconds())/1000 - float64(ts)
	if !m.have || off < m.base {
		m.base, m.have = off, true
	}
	m.frames++
	m.lagSum += off - m.base
}

// second closes one second and returns its frame count and average lag.
func (m *lagMeter) second() (frames, lag int) {
	frames = m.frames
	if frames > 0 {
		lag = int(m.lagSum / float64(frames))
	}
	m.frames, m.lagSum = 0, 0
	return frames, lag
}

// adapt is a stream's place on its ladder. Guarded by Stream.mu.
type adapt struct {
	steps     []Profile
	level     int
	bad       int       // seconds in a row behind
	badFrames int       // frames encoded in those seconds
	since     time.Time // when the current level started encoding
	upAt      time.Time // next try one step up
	upWait    time.Duration
	tryUp     bool // the current level is a try
	lag       int  // last second's lag, for the stats line
}

// fitLevel is the first lower level this PC should manage, judging by the
// pixels per second it actually encoded (fps frames of the current size),
// with some room to spare. Always at least one step down.
func (d *adapt) fitLevel(fps float64) int {
	cur := d.steps[d.level]
	capacity := fps * float64(cur.Width*cur.Width)
	for i := d.level + 1; i < len(d.steps); i++ {
		st := d.steps[i]
		if float64(st.FPS*st.Width*st.Width) <= 0.85*capacity {
			return i
		}
	}
	return len(d.steps) - 1
}

func newAdapt(p Profile) *adapt {
	return &adapt{steps: ladder(p), upWait: adaptUpFirst}
}

func (d *adapt) profile() Profile { return d.steps[d.level] }

// started is called when ffmpeg starts on the current level.
func (d *adapt) started(now time.Time) {
	d.since, d.bad, d.badFrames = now, 0, 0
}

// tick takes one second's numbers and says whether to restart ffmpeg
// (the level changed).
func (d *adapt) tick(now time.Time, frames, lag int) bool {
	d.lag = lag
	if now.Sub(d.since) < adaptWarmup || frames == 0 {
		// Nothing came out: a stall (lock screen, display off) is not
		// the encoder's fault; the stuck-stream logic handles it.
		return false
	}
	target := d.steps[d.level].FPS
	// Short of frames and they queue up — or far short of frames, where
	// each one alone takes long enough to encode to be felt.
	share := float64(frames) / float64(target)
	behind := share < adaptFPSShare && (lag >= adaptLagBehind || share < adaptFPSLow)
	if behind {
		d.bad++
		d.badFrames += frames
	} else {
		d.bad, d.badFrames = 0, 0
		if d.tryUp && now.Sub(d.since) >= adaptHold {
			d.tryUp = false // the step up held
			d.upWait = adaptUpFirst
			if d.level > 0 {
				d.upAt = now.Add(d.upWait)
			}
		}
	}
	switch {
	case d.bad >= adaptBadSecs && d.level+1 < len(d.steps):
		if d.tryUp && now.Sub(d.since) < adaptHold {
			d.upWait = min(d.upWait*2, adaptUpMax)
		}
		d.tryUp = false
		d.level = d.fitLevel(float64(d.badFrames) / float64(d.bad))
		d.upAt = now.Add(d.upWait)
		return true
	case d.level > 0 && d.bad == 0 && !d.upAt.IsZero() && !now.Before(d.upAt):
		d.level--
		d.tryUp = true
		d.upAt = time.Time{}
		return true
	}
	return false
}
