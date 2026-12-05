//go:build windows

package agent

import (
	"os"
	"testing"
)

// Run under Windows (or wine): converts the stock cursors and writes PNGs
// to $CURSOR_OUT for a look.
func TestReadStockCursors(t *testing.T) {
	load := user32.NewProc("LoadCursorW")
	for name, id := range map[string]uintptr{"arrow": 32512, "ibeam": 32513, "hand": 32649, "sizewe": 32644, "wait": 32514} {
		h, _, _ := load.Call(0, id)
		if h == 0 {
			t.Fatalf("%s: LoadCursor failed", name)
		}
		s := readCursor(h)
		if s == nil || len(s.png) == 0 {
			t.Fatalf("%s: no image", name)
		}
		t.Logf("%s: %d bytes, hot spot %d,%d", name, len(s.png), s.x, s.y)
		if dir := os.Getenv("CURSOR_OUT"); dir != "" {
			_ = os.WriteFile(dir+"/"+name+".png", s.png, 0o644)
		}
	}
}

// Smoke test of the drop folder lookup: must not crash and must fall back
// to the desktop when nothing better is under the point.
func TestDropTargetSmoke(t *testing.T) {
	desk, err := desktopDir()
	if err != nil || desk == "" {
		t.Fatalf("desktop: %q %v", desk, err)
	}
	d, note, err := platformDropTarget("point", 0.5, 0.5, "", false)
	t.Logf("point → %q (%s) %v", d, note, err)
	if err != nil || d == "" {
		t.Fatal("point lookup failed")
	}
	t.Logf("shell window path of a bogus handle: %q", shellWindowPath(12345))
	t.Logf("address bar of a bogus handle: %q", addressBarPath(12345))
}
