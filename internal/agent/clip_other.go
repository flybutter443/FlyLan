//go:build !windows

package agent

import (
	"log"
	"os"
	"sync"
)

// Off Windows a process-wide string stands in for the clipboard, so the
// sync can be tested end to end. With FLYLAN_FAKE_CLIP=<file> the file
// is the clipboard: write it to "copy on the PC".
var fakeClip struct {
	sync.Mutex
	text string
	seq  uint32
}

func syncFakeFile() {
	if f := os.Getenv("FLYLAN_FAKE_CLIP"); f != "" {
		if b, err := os.ReadFile(f); err == nil && string(b) != fakeClip.text {
			fakeClip.text = string(b)
			fakeClip.seq++
		}
	}
}

func clipboardSeq() uint32 {
	fakeClip.Lock()
	defer fakeClip.Unlock()
	syncFakeFile()
	return fakeClip.seq
}

func readClipboard() (string, error) {
	fakeClip.Lock()
	defer fakeClip.Unlock()
	syncFakeFile()
	return fakeClip.text, nil
}

func writeClipboard(text string) error {
	fakeClip.Lock()
	defer fakeClip.Unlock()
	fakeClip.text = text
	fakeClip.seq++
	if f := os.Getenv("FLYLAN_FAKE_CLIP"); f != "" {
		_ = os.WriteFile(f, []byte(text), 0o644)
	}
	log.Printf("clipboard set: %q", text)
	return nil
}
