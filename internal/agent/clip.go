package agent

import (
	"encoding/json"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// Clipboard sync (0.6.2), control sessions only:
//   - the page sends its clipboard text with Ctrl+V ("clip"), the agent puts
//     it on the PC's clipboard and the V that follows pastes it;
//   - when the PC's clipboard changes (someone copied there), controlling
//     pages get the text and put it on the viewer's clipboard.

// maxClip is the most clipboard text synced (bytes), well under the 256 KB
// a DataChannel message may carry.
const maxClip = 200 << 10

// clipSet is the clipboard sequence number right after the agent itself set
// the clipboard, so that change is not sent back.
var clipSet atomic.Uint32

func (a *Agent) setClipboard(text string) error {
	if err := writeClipboard(text); err != nil {
		return err
	}
	clipSet.Store(clipboardSeq())
	return nil
}

// clipLoop sends the PC's clipboard text to a controlling page when it
// changes while that page controls.
func (a *Agent) clipLoop(dc *webrtc.DataChannel, sub *Sub, done chan struct{}) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	seen := clipboardSeq()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		seq := clipboardSeq()
		if seq == seen {
			continue
		}
		seen = seq
		sub.mu.Lock()
		on := sub.want == a.ctl || sub.want == a.wctl
		sub.mu.Unlock()
		if !on || seq == clipSet.Load() {
			continue
		}
		text, err := readClipboard()
		if err != nil || text == "" || len(text) > maxClip {
			continue
		}
		b, _ := json.Marshal(proto.Clip{Type: "clip", Text: text})
		if dc.SendText(string(b)) != nil {
			return
		}
	}
}
