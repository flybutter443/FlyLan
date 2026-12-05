package agent

import (
	"testing"
	"time"
)

func TestLadder(t *testing.T) {
	got := ladder(Profile{Name: "high", Width: 1920, FPS: 60, Kbps: 8000})
	want := [][2]int{{1920, 60}, {1920, 40}, {1920, 30}, {1600, 30}, {1280, 30}, {960, 20}, {640, 15}}
	if len(got) != len(want) {
		t.Fatalf("got %d steps: %+v", len(got), got)
	}
	for i, w := range want {
		if got[i].Width != w[0] || got[i].FPS != w[1] || got[i].Name != "high" {
			t.Fatalf("step %d = %+v, want %v", i, got[i], w)
		}
		if i > 0 && (got[i].Kbps > got[i-1].Kbps || got[i].Kbps < 8000*50/100) {
			t.Fatalf("step %d kbps %d", i, got[i].Kbps)
		}
	}
	low := ladder(Profile{Name: "low", Width: 960, FPS: 30, Kbps: 2000})
	if len(low) != 3 || low[1].FPS != 20 || low[2].Width != 640 || low[0].Kbps != 2000 {
		t.Fatalf("low ladder %+v", low)
	}
}

func TestLagMeter(t *testing.T) {
	t0 := time.Now()
	m := &lagMeter{start: t0}
	// First frame arrives 30 ms after capture, then frames queue up:
	// each one arrives 33 ms apart but was captured 16 ms apart.
	for i := 0; i < 10; i++ {
		m.frame(t0.Add(time.Duration(30+33*i)*time.Millisecond), int64(16*i))
	}
	frames, lag := m.second()
	if frames != 10 || lag < 60 || lag > 90 { // average of 0,17,…,153
		t.Fatalf("frames %d lag %d", frames, lag)
	}
	if f, l := m.second(); f != 0 || l != 0 {
		t.Fatalf("empty second %d %d", f, l)
	}
}

func TestAdaptStepsDownAndBackUp(t *testing.T) {
	d := newAdapt(Profile{Width: 1920, FPS: 60, Kbps: 8000})
	now := time.Now()
	d.started(now)
	sec := func(frames, lag int) bool { now = now.Add(time.Second); return d.tick(now, frames, lag) }

	// Warm-up seconds never count.
	for i := 0; i < 2; i++ {
		if sec(10, 500) {
			t.Fatal("changed during warm-up")
		}
	}
	// Keeping up: no change.
	for i := 0; i < 10; i++ {
		if sec(60, 5) {
			t.Fatal("changed while keeping up")
		}
	}
	// Somewhat fewer frames but no queue is not "behind".
	for i := 0; i < 5; i++ {
		if sec(45, 10) {
			t.Fatal("changed without lag")
		}
	}
	// No frames at all (lock screen) is not the encoder's fault.
	for i := 0; i < 5; i++ {
		if sec(0, 0) {
			t.Fatal("changed on a stall")
		}
	}
	// Behind for three seconds → one step down.
	sec(50, 120)
	sec(50, 120)
	if !sec(50, 120) || d.level != 1 || d.profile().FPS != 40 {
		t.Fatalf("level %d %+v", d.level, d.profile())
	}
	d.started(now)
	// Fine at 40 fps; after the wait it tries 60 again.
	for i := 0; i < int(adaptUpFirst/time.Second)-1; i++ {
		if sec(40, 3) {
			t.Fatalf("changed early at %d", i)
		}
	}
	if !sec(40, 3) || d.level != 0 {
		t.Fatalf("did not try up, level %d", d.level)
	}
	d.started(now)
	// The try fails quickly: back down, and the next try waits twice as long.
	for i := 0; i < 5; i++ {
		sec(50, 100)
	}
	if d.level != 1 || d.upWait != 2*adaptUpFirst {
		t.Fatalf("level %d wait %v", d.level, d.upWait)
	}
	d.started(now)
	for i := 0; i < int(2*adaptUpFirst/time.Second)-1; i++ {
		if sec(40, 3) {
			t.Fatalf("second try too early at %d", i)
		}
	}
	if !sec(40, 3) || d.level != 0 {
		t.Fatal("no second try")
	}
	d.started(now)
	// This time it holds: the wait resets.
	for i := 0; i < 30; i++ {
		if sec(60, 4) {
			t.Fatal("changed while holding")
		}
	}
	if d.level != 0 || d.tryUp || d.upWait != adaptUpFirst {
		t.Fatalf("level %d try %v wait %v", d.level, d.tryUp, d.upWait)
	}
}

func TestAdaptFarShortWithoutQueue(t *testing.T) {
	d := newAdapt(Profile{Width: 1920, FPS: 60, Kbps: 8000})
	now := time.Now()
	d.started(now)
	changed := false
	for i := 0; i < 6 && !changed; i++ {
		now = now.Add(time.Second)
		changed = d.tick(now, 20, 5)
	}
	// 20 fps of 1920 wide: 1280×30 needs 0.67 of that, 1600×30 0.97.
	if !changed || d.profile().Width != 1280 || d.profile().FPS != 30 {
		t.Fatalf("20 of 60 fps should go straight to 1280×30, got %+v", d.profile())
	}
}

func TestAdaptBottomStaysPut(t *testing.T) {
	d := newAdapt(Profile{Width: 640, FPS: 15, Kbps: 500})
	now := time.Now()
	d.started(now)
	for i := 0; i < 20; i++ {
		now = now.Add(time.Second)
		if d.tick(now, 5, 300) {
			t.Fatal("no lower step exists")
		}
	}
}

func TestEncoderArgsMFAndX264(t *testing.T) {
	mf := encoderArgs("h264_mf", Profile{Width: 1920, FPS: 60, Kbps: 8000})
	has := func(args []string, k, v string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == k && args[i+1] == v {
				return true
			}
		}
		return false
	}
	if !has(mf, "-hw_encoding", "true") || !has(mf, "-rate_control", "cbr") || !has(mf, "-scenario", "display_remoting") || !has(mf, "-flags", "+low_delay") {
		t.Fatalf("unexpected h264_mf args: %v", mf)
	}
	x264 := encoderArgs("libx264", Profile{Width: 1920, FPS: 30, Kbps: 8000})
	if !has(x264, "-bufsize", "4000k") || !has(x264, "-g", "60") {
		t.Fatalf("unexpected libx264 args: %v", x264)
	}
}
