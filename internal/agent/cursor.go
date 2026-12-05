package agent

import (
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// cursorShape is one pointer image as PNG with its hot spot.
type cursorShape struct {
	png  []byte
	x, y int
}

// cursorCache remembers converted shapes by cursor handle; Windows reuses
// a handful of handles (arrow, I-beam, hand, resize…).
type cursorCache struct {
	mu     sync.Mutex
	shapes map[string]*cursorShape
}

func newCursorCache() *cursorCache { return &cursorCache{shapes: map[string]*cursorShape{}} }

// current returns the visible pointer's key and shape, or hidden.
func (c *cursorCache) current() (key string, hidden bool, shape *cursorShape) {
	key, hidden, read := currentCursor()
	if hidden || key == "" {
		return "", hidden, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.shapes[key]; ok {
		return key, false, s
	}
	s := read()
	if s == nil {
		return "", false, nil
	}
	if len(c.shapes) > 200 {
		c.shapes = map[string]*cursorShape{}
	}
	c.shapes[key] = s
	return key, false, s
}

// cursorLoop sends the pointer shape to a controlling page whenever it
// changes, while that page watches the pointer-less picture.
func (a *Agent) cursorLoop(dc *webrtc.DataChannel, sub *Sub, done chan struct{}) {
	t := time.NewTicker(30 * time.Millisecond)
	defer t.Stop()
	sent := map[string]bool{}
	last := "\x00"
	logged := 0
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		sub.mu.Lock()
		on := sub.want == a.ctl || sub.want == a.wctl
		sub.mu.Unlock()
		if !on {
			last = "\x00"
			continue
		}
		key, hidden, shape := a.cursors.current()
		state := key
		switch {
		case hidden:
			state = "hide"
		case shape == nil:
			state, key = "unknown", "" // page falls back to an arrow
		}
		if state == last {
			continue
		}
		if logged < 20 { // enough to see what this PC reports
			logged++
			if shape != nil {
				a.logf("cursor %s (%d-byte image, hot spot %d,%d)", key, len(shape.png), shape.x, shape.y)
			} else {
				a.logf("cursor %s", state)
			}
		}
		m := proto.Cursor{Type: "cur", Key: key, Hide: hidden}
		if shape != nil && !sent[key] {
			m.PNG, m.X, m.Y = base64.StdEncoding.EncodeToString(shape.png), shape.x, shape.y
		}
		b, _ := json.Marshal(m)
		if dc.SendText(string(b)) != nil {
			return
		}
		if shape != nil {
			sent[key] = true
		}
		last = state
	}
}
