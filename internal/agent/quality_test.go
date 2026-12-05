//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// The flag defaults and the defaults the wall page shows must agree.
func TestDefaultsMatchProto(t *testing.T) {
	d := proto.DefaultQuality()
	for _, c := range []struct {
		p Profile
		s *proto.ProfileSpec
	}{{DefaultWANLow, d.WANLow}, {DefaultWANHigh, d.WANHigh}} {
		if c.p.Width != c.s.Width || c.p.FPS != c.s.FPS || c.p.Kbps != c.s.Kbps {
			t.Fatalf("%v vs %+v", c.p, *c.s)
		}
	}
}

// 画质 settings replace the flag profiles entry by entry; a running ffmpeg
// restarts on the new profile (errLevel), an idle stream just takes it.
func TestApplyQuality(t *testing.T) {
	ff := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ff, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	low, _ := ParseProfile("low", "960x30x2000")
	high, _ := ParseProfile("high", "1920x60x8000")
	a := &Agent{ffmpeg: ff, encoder: "libx264", logf: t.Logf, cfg: Config{Low: low, High: high}}
	a.low, a.high = newStream(a, low), newStream(a, high)
	ctl := high
	ctl.Name, ctl.NoMouse = "ctl", true
	a.ctl = newStream(a, ctl)
	wl, wh := DefaultWANLow, DefaultWANHigh
	wc := wh
	wc.Name, wc.NoMouse = "wan-ctl", true
	a.wlow, a.whigh, a.wctl = newWANStream(a, wl), newWANStream(a, wh), newWANStream(a, wc)

	a.low.subs[&Sub{}] = struct{}{}
	done := make(chan error, 1)
	go func() {
		_, err := a.low.encode("test")
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)

	a.applyQuality(proto.Quality{Low: &proto.ProfileSpec{Width: 1280, FPS: 20, Kbps: 3000}, WANHigh: &proto.ProfileSpec{Width: 1280, FPS: 24, Kbps: 1500}})
	select {
	case err := <-done:
		if err != errLevel {
			t.Fatalf("err = %v, want errLevel", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ffmpeg kept the old profile")
	}
	if p := a.low.Profile(); p.Width != 1280 || p.FPS != 20 || p.Kbps != 3000 || p.Name != "low" {
		t.Fatalf("low %+v", p)
	}
	if p := a.high.Profile(); p != high {
		t.Fatalf("high changed: %+v", p)
	}
	if p := a.wctl.Profile(); p.Width != 1280 || p.FPS != 24 || !p.NoMouse || p.Name != "wan-ctl" {
		t.Fatalf("wan-ctl %+v", p)
	}
	if p, _, _, _ := a.whigh.Quality(); p.Kbps != 1500 {
		t.Fatalf("wan-high ladder not rebuilt: %+v", p)
	}
	// Clearing the settings goes back to the flags.
	a.applyQuality(proto.Quality{})
	if p := a.low.Profile(); p != low {
		t.Fatalf("low back to %+v", p)
	}
	if p := a.whigh.Profile(); p != wh {
		t.Fatalf("wan-high back to %+v", p)
	}
	// Out-of-range settings are ignored.
	a.applyQuality(proto.Quality{Low: &proto.ProfileSpec{Width: 99999, FPS: 30, Kbps: 2000}})
	if p := a.low.Profile(); p != low {
		t.Fatalf("bad settings applied: %+v", p)
	}
}

// A paused picture (q "off", 0.11.0) leaves its stream, so ffmpeg stops when
// nobody else watches; the next switch brings it back.
func TestSubPause(t *testing.T) {
	ff := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ff, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	low, _ := ParseProfile("low", "960x30x2000")
	a := &Agent{ffmpeg: ff, encoder: "libx264", logf: t.Logf, sources: []string{"test"}}
	s := newStream(a, low)
	sub := &Sub{}
	s.Switch(sub)
	if s.idle() || sub.Paused() {
		t.Fatal("not watching")
	}
	sub.Pause()
	if !s.idle() || !sub.Paused() {
		t.Fatal("still fed after pause")
	}
	s.Switch(sub)
	if s.idle() || sub.Paused() {
		t.Fatal("not back after switch")
	}
	sub.Close()
}

// When all viewers leave a stream, its adaptive quality resets so a brief CPU
// spike does not lock the next control session in a low resolution.
func TestStreamResetsAdaptWhenIdle(t *testing.T) {
	ff := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ff, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	high, _ := ParseProfile("high", "1920x60x8000")
	a := &Agent{ffmpeg: ff, encoder: "libx264", logf: t.Logf, sources: []string{"test"}}
	s := newStream(a, high)
	s.mu.Lock()
	s.adapt.level = 3
	s.mu.Unlock()
	sub := &Sub{}
	s.Switch(sub)
	time.Sleep(100 * time.Millisecond)
	sub.Close()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		running, level := s.running, s.adapt.level
		s.mu.Unlock()
		if !running {
			if level != 0 {
				t.Fatalf("adapt level after idle stop = %d, want 0", level)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("libx264 stream did not stop promptly when idle")
}
