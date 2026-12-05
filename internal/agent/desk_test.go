//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// A desktop switch (lock screen, UAC under the Windows service) ends the
// running ffmpeg at once with errDesk, so run() starts it on the new desktop.
func TestEncodeStopsOnDesktopSwitch(t *testing.T) {
	ff := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ff, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, _ := ParseProfile("low", "960x30x2000")
	a := &Agent{ffmpeg: ff, encoder: "libx264", logf: t.Logf}
	s := newStream(a, p)
	s.subs[&Sub{}] = struct{}{} // somebody watches
	type res struct {
		n   int
		err error
	}
	done := make(chan res, 1)
	go func() {
		n, err := s.encode("test")
		done <- res{n, err}
	}()
	time.Sleep(300 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("ended before the switch: %+v", r)
	default:
	}
	deskGen.Add(1)
	select {
	case r := <-done:
		if r.err != errDesk {
			t.Fatalf("err = %v, want errDesk", r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ffmpeg kept running after the desktop switch")
	}
}

// "clip" sets the PC clipboard for control sessions only; the agent's own
// change is not sent back to the page.
func TestClipFromPage(t *testing.T) {
	a := &Agent{logf: t.Logf, peers: map[string]*peer{}, input: &recInput{}, sources: []string{"ddagrab"}}
	_ = writeClipboard("before")
	a.onInput(&peer{}, proto.Control{Input: "clip", Text: "view only"})
	if s, _ := readClipboard(); s != "before" {
		t.Fatalf("view-only page set the clipboard: %q", s)
	}
	a.onInput(&peer{control: true}, proto.Control{Input: "clip", Text: "你好\nworld"})
	if s, _ := readClipboard(); s != "你好\nworld" {
		t.Fatalf("clipboard = %q", s)
	}
	if clipSet.Load() != clipboardSeq() {
		t.Fatal("own change not marked, it would echo back")
	}
	a.onInput(&peer{control: true}, proto.Control{Input: "clip", Text: strings.Repeat("x", maxClip+1)})
	if s, _ := readClipboard(); s != "你好\nworld" {
		t.Fatal("oversized text accepted")
	}
}
