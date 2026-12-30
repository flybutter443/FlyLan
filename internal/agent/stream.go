package agent

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Sub is one viewer's video track. It is fed by exactly one Stream at a time;
// switching quality moves it to another Stream on that stream's next
// keyframe, so the picture never breaks up in between.
type Sub struct {
	track *webrtc.TrackLocalStaticSample

	mu     sync.Mutex
	cur    *Stream // stream currently feeding the track
	want   *Stream // stream the viewer asked for
	last   time.Time
	frames atomic.Int64 // frames written since the last stat
	w, h   int
	closed bool
	// paused: the page does not show this picture (hidden tab, card
	// scrolled away, another PC enlarged; 0.11.0), so no stream feeds it.
	paused bool
}

// liveControls lets a running in-process native encoder apply quality changes
// and instant keyframe requests (RTCP PLI/FIR or viewer switch) without
// restarting the stream.
type liveControls interface {
	ApplyProfile(p Profile) bool
	RequestKeyFrame()
}

// Stream runs one encoder session (in-process native GPU pipeline or ffmpeg
// fallback) for one profile while it has subscribers.
type Stream struct {
	a       *Agent
	profile Profile

	mu      sync.Mutex
	subs    map[*Sub]struct{}
	running bool
	wake    chan struct{}
	adapt   *adapt // guarded by mu
	// net is set on the outside (WAN) streams only: it follows what the
	// viewers' networks can carry. Guarded by mu.
	net *netAdapt
	// stop ends the running encoder; live handles hot in-process updates
	// without restarting; reconf makes an ffmpeg stop restart on a new
	// profile (画质 settings changed). Guarded by mu.
	stop   context.CancelFunc
	live   liveControls
	reconf bool
}

func newStream(a *Agent, p Profile) *Stream {
	return &Stream{a: a, profile: p, subs: map[*Sub]struct{}{}, wake: make(chan struct{}, 1), adapt: newAdapt(p)}
}

// newWANStream is a stream for viewers outside the PC's network.
func newWANStream(a *Agent, p Profile) *Stream {
	s := newStream(a, p)
	s.net = newNetAdapt(p)
	return s
}

// setProfile switches the stream to a new configured profile (the wall's
// 画质 settings, 0.8.0). An in-process native encoder applies bitrate/FPS hot
// without restarting; ffmpeg restarts on it while viewers keep the last
// picture until the new stream's first keyframe.
func (s *Stream) setProfile(p Profile) bool {
	s.mu.Lock()
	p.Name, p.NoMouse = s.profile.Name, s.profile.NoMouse
	if p == s.profile {
		s.mu.Unlock()
		return false
	}
	s.profile = p
	s.adapt = newAdapt(p)
	if s.net != nil {
		s.net = newNetAdapt(p)
	}
	live := s.live
	cur := s.currentLocked()
	if live != nil && live.ApplyProfile(cur) {
		s.mu.Unlock()
		return true
	}
	stop := s.stop
	s.reconf = stop != nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	return true
}

// RequestKeyFrame asks an active in-process native encoder for an immediate
// IDR keyframe (e.g. on viewer switch or RTCP PLI/FIR).
func (s *Stream) RequestKeyFrame() {
	s.mu.Lock()
	live := s.live
	s.mu.Unlock()
	if live != nil {
		live.RequestKeyFrame()
	}
}

// Profile is the configured profile (before any step down).
func (s *Stream) Profile() Profile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.profile
}

// WAN reports whether this is an outside stream.
func (s *Stream) WAN() bool { return s.net != nil }

// netReport takes one viewer's packet loss (0..1) on an outside stream.
func (s *Stream) netReport(loss float64) {
	s.mu.Lock()
	if s.net != nil {
		s.net.report(loss)
	}
	s.mu.Unlock()
}

// currentLocked is the profile ffmpeg should run: the encoder's ladder
// step, capped by the network's on outside streams. s.mu must be held.
func (s *Stream) currentLocked() Profile {
	p := s.adapt.profile()
	if s.net != nil {
		p = s.net.limit(p)
	}
	return p
}

// report passes a viewer's loss to the stream feeding it.
func (sub *Sub) report(loss float64) {
	sub.mu.Lock()
	cur := sub.cur
	sub.mu.Unlock()
	if cur != nil {
		cur.netReport(loss)
	}
}

// requestKeyFrame asks the viewer's target (or current) stream for an instant IDR.
func (sub *Sub) requestKeyFrame() {
	sub.mu.Lock()
	target := sub.want
	if target == nil {
		target = sub.cur
	}
	sub.mu.Unlock()
	if target != nil {
		target.RequestKeyFrame()
	}
}

// errLevel ends an ffmpeg run so it restarts on another quality level.
var errLevel = errString("quality level changed")

// errDesk ends an ffmpeg run because the screen switched desktops.
var errDesk = errString("desktop switched")

// deskGen counts desktop switches (Windows service only; 0 otherwise).
var deskGen atomic.Uint64

// Quality is what the stream encodes right now: the profile in use, the
// last second's encode delay in ms, whether that profile is below the
// configured one because this PC could not keep up, and (outside streams)
// because the viewers' network could not carry it.
func (s *Stream) Quality() (p Profile, lag int, reduced, netDown bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLocked(), s.adapt.lag, s.adapt.level > 0, s.net != nil && s.net.level > 0
}

// Switch points sub at stream s. The old stream keeps feeding it until s
// produces a keyframe; an in-process native encoder immediately forces an IDR.
// Any previously requested stream that has not taken over yet is dropped at
// once so rapid low -> high -> ctl transitions do not spin up multiple encoders.
func (s *Stream) Switch(sub *Sub) {
	sub.mu.Lock()
	if sub.closed || sub.want == s {
		sub.mu.Unlock()
		return
	}
	prevWant, cur := sub.want, sub.cur
	sub.want, sub.paused = s, false
	sub.mu.Unlock()
	if prevWant != nil && prevWant != cur && prevWant != s {
		prevWant.remove(sub)
	}
	s.add(sub)
	s.RequestKeyFrame()
}

func (s *Stream) add(sub *Sub) {
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	start := !s.running
	s.running = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if start {
		go s.run()
	}
}

func (s *Stream) remove(sub *Sub) {
	s.mu.Lock()
	delete(s.subs, sub)
	s.mu.Unlock()
}

// Pause detaches sub from its streams until the next Switch; a stream left
// without viewers stops its ffmpeg a few seconds later.
func (sub *Sub) Pause() {
	sub.mu.Lock()
	cur, want := sub.cur, sub.want
	sub.cur, sub.want, sub.paused = nil, nil, true
	sub.mu.Unlock()
	if cur != nil {
		cur.remove(sub)
	}
	if want != nil && want != cur {
		want.remove(sub)
	}
}

// Paused reports whether the page paused this picture.
func (sub *Sub) Paused() bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.paused
}

// Close detaches sub from every stream.
func (sub *Sub) Close() {
	sub.mu.Lock()
	sub.closed = true
	cur, want := sub.cur, sub.want
	sub.mu.Unlock()
	if cur != nil {
		cur.remove(sub)
	}
	if want != nil {
		want.remove(sub)
	}
}

func (s *Stream) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs) == 0
}

// run keeps ffmpeg going while anyone watches, and stops it a few seconds
// after the last viewer leaves (a quick low→high→low flip does not restart).
func (s *Stream) run() {
	log := s.a.logf
	sources := s.a.sources
	srcIdx := 0
	backoff := time.Second
	for {
		if s.idle() {
			idleWait := 5 * time.Second
			if s.a.encoder == "libx264" {
				idleWait = 500 * time.Millisecond
			}
			select {
			case <-s.wake:
				continue
			case <-time.After(idleWait):
			}
			s.mu.Lock()
			if len(s.subs) == 0 {
				s.running = false
				// Reset adaptive step-downs once nobody watches, so a brief
				// CPU spike never leaves the next control session stuck blurry.
				s.adapt = newAdapt(s.profile)
				if s.net != nil {
					// The next viewer may sit on another network: start over.
					s.net = newNetAdapt(s.profile)
				}
				s.mu.Unlock()
				log("%s: stopped (no viewers)", s.profile.Name)
				return
			}
			s.mu.Unlock()
		}
		source := sources[srcIdx]
		started := time.Now()
		n, err := s.encode(source)
		if err == errDesk {
			// Back to the preferred capture source: a fallback taken on the
			// lock screen should not stick on the desktop.
			log("%s: screen moved to the %s desktop, restarting capture", s.profile.Name, inputDesktop())
			srcIdx, backoff = 0, time.Second
			continue
		}
		if err == errLevel {
			p, _, _, _ := s.Quality()
			log("%s: quality level changed (encoder or network), now %dpx %dfps %dkbps", s.profile.Name, p.Width, p.FPS, p.Kbps)
			s.a.setSource(source)
			backoff = time.Second
			continue
		}
		log("%s: %s (%s, %s) ended after %d frames: %v", s.profile.Name, map[bool]string{true: "native", false: "ffmpeg"}[source == nativeSource], source, s.a.activeEncoder(), n, err)
		if n == 0 && time.Since(started) < 10*time.Second && srcIdx+1 < len(sources) {
			srcIdx++
			log("%s: falling back to capture source %s", s.profile.Name, sources[srcIdx])
			continue
		}
		if n > 0 {
			backoff = time.Second
			s.a.setSource(source)
		} else if backoff < 10*time.Second {
			backoff *= 2
		}
		time.Sleep(backoff)
	}
}

// encode runs one capture/encode session for source: in-process native GPU
// pipeline for dxgi_native, or ffmpeg subprocess for all fallback sources.
func (s *Stream) encode(source string) (int, error) {
	if source == nativeSource {
		return s.encodeNative()
	}
	ffEnc, err := s.a.ffmpegEncoder()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.mu.Lock()
	prof := s.currentLocked()
	s.stop, s.reconf = cancel, false
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stop = nil
		s.mu.Unlock()
	}()
	gen := deskGen.Load() // before ffmpeg picks its desktop
	var stderr bytes.Buffer
	out, wait, err := startFFmpeg(ctx, s.a.ffmpeg, BuildArgs(source, ffEnc, prof), &limitedWriter{w: &stderr, n: 4096})
	if err != nil {
		return 0, err
	}
	started := time.Now()
	s.mu.Lock()
	s.adapt.started(started)
	if s.net != nil {
		s.net.started(started)
	}
	s.mu.Unlock()
	meter := &lagMeter{start: started}
	tick := started.Add(time.Second)
	changed := false
	var switched atomic.Bool

	// Stop ffmpeg once the stream has been idle for a while, or at once when
	// the screen moved to another desktop (lock screen, UAC) under the
	// Windows service, so it starts again on that one. On CPU encoding
	// (libx264), stop an unused stream quickly (~500 ms) so wall->high->ctl
	// transitions do not pile up multiple CPU encoders at once.
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		idleLimit := 20 // 5 s (20 × 250 ms) for hardware encoders
		if s.a.encoder == "libx264" {
			idleLimit = 2 // 500 ms for CPU encoding
		}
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
					if idleTicks >= idleLimit {
						cancel()
						return
					}
				} else {
					idleTicks = 0
				}
			}
		}
	}()

	r := NewFLVReader(out)
	n := 0
	for {
		fr, err := r.Next()
		if err != nil {
			stopped := ctx.Err() != nil
			if err == io.EOF || stopped {
				err = nil
			}
			cancel()
			_ = wait() // stderr is complete after wait
			if msg := firstLine(stderr.String()); msg != "" && err == nil && !stopped {
				err = errString(msg)
			}
			s.mu.Lock()
			if s.reconf {
				changed, s.reconf = true, false
			}
			s.mu.Unlock()
			if changed {
				err = errLevel
			}
			if switched.Load() || deskGen.Load() != gen {
				err = errDesk
			}
			return n, err
		}
		n++
		if n == 1 {
			s.a.setSource(source)
		}
		now := time.Now()
		meter.frame(now, fr.TS)
		s.deliver(fr)
		for !changed && now.After(tick) {
			frames, lag := meter.second()
			tick = tick.Add(time.Second)
			s.mu.Lock()
			changed = s.adapt.tick(tick, frames, lag)
			if s.net != nil && s.net.tick(tick) {
				changed = true
			}
			s.mu.Unlock()
			if changed {
				cancel()
			}
		}
	}
}

func (s *Stream) deliver(fr *Frame) {
	s.mu.Lock()
	subs := make([]*Sub, 0, len(s.subs))
	for sub := range s.subs {
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	var drop []*Sub
	type move struct {
		sub  *Sub
		from *Stream
	}
	var moved []move
	for _, sub := range subs {
		sub.mu.Lock()
		switch {
		case sub.closed:
			drop = append(drop, sub)
		case sub.cur == s: // also while waiting for the wanted stream's keyframe
			sub.write(fr)
		case sub.want == s && fr.Key:
			if sub.cur != nil {
				moved = append(moved, move{sub, sub.cur})
			}
			sub.cur = s
			sub.write(fr)
		case sub.want != s && sub.cur != s:
			drop = append(drop, sub)
		}
		sub.mu.Unlock()
	}
	for _, sub := range drop {
		s.remove(sub)
	}
	for _, m := range moved {
		m.from.remove(m.sub)
	}
}

type sampleWriter interface {
	WriteSample(media.Sample) error
}

// writeSampleAt stamps data at the wall-clock time now so RTP timestamps stay
// aligned with RTCP Sender Reports across arbitrary pauses (e.g. when a wall
// tile is paused with q:"off" while another PC is controlled).
//
// Pion's TrackLocalStaticSample advances its packetizer timestamp AFTER
// packetizing the sample's payload, and skips timestamps without emitting RTP
// packets when Data is empty. Advancing by the real wall-clock gap first (in
// <=1h chunks to avoid uint32 90kHz overflow) and then writing Data with
// Duration 0 ensures the resumed frame carries the true current timestamp
// instead of a stale pre-pause timestamp that poisons Chrome's jitter buffer.
func writeSampleAt(w sampleWriter, now time.Time, last *time.Time, data []byte) error {
	if last.IsZero() {
		*last = now
	} else {
		elapsed := now.Sub(*last)
		if elapsed < time.Millisecond {
			elapsed = time.Millisecond
			*last = last.Add(time.Millisecond)
		} else {
			*last = now
		}
		for elapsed > 0 {
			chunk := elapsed
			if chunk > time.Hour {
				chunk = time.Hour
			}
			if err := w.WriteSample(media.Sample{Duration: chunk}); err != nil {
				return err
			}
			elapsed -= chunk
		}
	}
	return w.WriteSample(media.Sample{Data: data, Duration: 0})
}

// write must hold sub.mu.
func (sub *Sub) write(fr *Frame) {
	sub.w, sub.h = fr.Width, fr.Height
	_ = writeSampleAt(sub.track, time.Now(), &sub.last, fr.Data)
	sub.frames.Add(1)
}

type errString string

func (e errString) Error() string { return string(e) }

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		q := p
		if len(q) > l.n {
			q = q[:l.n]
		}
		l.n -= len(q)
		_, _ = l.w.Write(q)
	}
	return len(p), nil
}
