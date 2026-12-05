package agent

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// injector sends synthetic input to this PC's desktop. Coordinates of
// moveAbs are 0..1 of the captured picture: the primary monitor for
// ddagrab, the whole virtual desktop for gdigrab (virtual = true).
type injector interface {
	moveAbs(x, y float64, virtual bool) error
	moveRel(dx, dy int) error
	button(b int, down bool) error
	wheel(dx, dy int) error
	key(k keyDef, down bool) error
	// keyVK sends one key by virtual key and scan code; combo presses keys
	// in order and lets go in reverse as one batch (0.13.0).
	keyVK(k keyDef, down bool) error
	combo(keys []keyDef) error
	// lock locks the PC (Win+L) and sas sends Ctrl+Alt+Del: both are taken
	// by the viewer's own Windows, so the page has buttons for them (0.6.1).
	lock() error
	sas() error
}

// keyDef is a PC set-1 scan code; ext adds the E0 prefix. vk is used
// instead for the few keys without a usable scan code (Pause).
type keyDef struct {
	sc   uint16
	ext  bool
	vk   uint16
	byVK bool // pressed by virtual key (shortcut buttons, 0.13.0)
}

// keyCodes maps KeyboardEvent.code to scan codes. Scan codes (not virtual
// keys) are what games reading DirectInput or raw input expect, and they
// do not depend on the keyboard layout on either side.
var keyCodes = map[string]keyDef{
	"Escape": {sc: 0x01}, "Digit1": {sc: 0x02}, "Digit2": {sc: 0x03}, "Digit3": {sc: 0x04}, "Digit4": {sc: 0x05},
	"Digit5": {sc: 0x06}, "Digit6": {sc: 0x07}, "Digit7": {sc: 0x08}, "Digit8": {sc: 0x09}, "Digit9": {sc: 0x0A},
	"Digit0": {sc: 0x0B}, "Minus": {sc: 0x0C}, "Equal": {sc: 0x0D}, "Backspace": {sc: 0x0E}, "Tab": {sc: 0x0F},
	"KeyQ": {sc: 0x10}, "KeyW": {sc: 0x11}, "KeyE": {sc: 0x12}, "KeyR": {sc: 0x13}, "KeyT": {sc: 0x14},
	"KeyY": {sc: 0x15}, "KeyU": {sc: 0x16}, "KeyI": {sc: 0x17}, "KeyO": {sc: 0x18}, "KeyP": {sc: 0x19},
	"BracketLeft": {sc: 0x1A}, "BracketRight": {sc: 0x1B}, "Enter": {sc: 0x1C}, "ControlLeft": {sc: 0x1D},
	"KeyA": {sc: 0x1E}, "KeyS": {sc: 0x1F}, "KeyD": {sc: 0x20}, "KeyF": {sc: 0x21}, "KeyG": {sc: 0x22},
	"KeyH": {sc: 0x23}, "KeyJ": {sc: 0x24}, "KeyK": {sc: 0x25}, "KeyL": {sc: 0x26}, "Semicolon": {sc: 0x27},
	"Quote": {sc: 0x28}, "Backquote": {sc: 0x29}, "ShiftLeft": {sc: 0x2A}, "Backslash": {sc: 0x2B},
	"KeyZ": {sc: 0x2C}, "KeyX": {sc: 0x2D}, "KeyC": {sc: 0x2E}, "KeyV": {sc: 0x2F}, "KeyB": {sc: 0x30},
	"KeyN": {sc: 0x31}, "KeyM": {sc: 0x32}, "Comma": {sc: 0x33}, "Period": {sc: 0x34}, "Slash": {sc: 0x35},
	"ShiftRight": {sc: 0x36}, "NumpadMultiply": {sc: 0x37}, "AltLeft": {sc: 0x38}, "Space": {sc: 0x39},
	"CapsLock": {sc: 0x3A}, "F1": {sc: 0x3B}, "F2": {sc: 0x3C}, "F3": {sc: 0x3D}, "F4": {sc: 0x3E},
	"F5": {sc: 0x3F}, "F6": {sc: 0x40}, "F7": {sc: 0x41}, "F8": {sc: 0x42}, "F9": {sc: 0x43}, "F10": {sc: 0x44},
	"NumLock": {sc: 0x45, ext: true}, "ScrollLock": {sc: 0x46}, "Numpad7": {sc: 0x47}, "Numpad8": {sc: 0x48},
	"Numpad9": {sc: 0x49}, "NumpadSubtract": {sc: 0x4A}, "Numpad4": {sc: 0x4B}, "Numpad5": {sc: 0x4C},
	"Numpad6": {sc: 0x4D}, "NumpadAdd": {sc: 0x4E}, "Numpad1": {sc: 0x4F}, "Numpad2": {sc: 0x50},
	"Numpad3": {sc: 0x51}, "Numpad0": {sc: 0x52}, "NumpadDecimal": {sc: 0x53}, "IntlBackslash": {sc: 0x56},
	"F11": {sc: 0x57}, "F12": {sc: 0x58}, "IntlRo": {sc: 0x73}, "IntlYen": {sc: 0x7D},
	"NumpadEnter": {sc: 0x1C, ext: true}, "ControlRight": {sc: 0x1D, ext: true}, "NumpadDivide": {sc: 0x35, ext: true},
	"PrintScreen": {sc: 0x37, ext: true}, "AltRight": {sc: 0x38, ext: true}, "Home": {sc: 0x47, ext: true},
	"ArrowUp": {sc: 0x48, ext: true}, "PageUp": {sc: 0x49, ext: true}, "ArrowLeft": {sc: 0x4B, ext: true},
	"ArrowRight": {sc: 0x4D, ext: true}, "End": {sc: 0x4F, ext: true}, "ArrowDown": {sc: 0x50, ext: true},
	"PageDown": {sc: 0x51, ext: true}, "Insert": {sc: 0x52, ext: true}, "Delete": {sc: 0x53, ext: true},
	"MetaLeft": {sc: 0x5B, ext: true}, "MetaRight": {sc: 0x5C, ext: true}, "ContextMenu": {sc: 0x5D, ext: true},
	"Pause": {vk: 0x13},
}

// virtualKey is the Windows virtual key of a KeyboardEvent.code, for
// shortcuts: hotkeys are matched by virtual key, and a scan-code-only
// event leaves that to the PC's keyboard layout.
func virtualKey(code string) uint16 {
	switch {
	case len(code) == 4 && code[:3] == "Key" && code[3] >= 'A' && code[3] <= 'Z':
		return uint16(code[3])
	case len(code) == 6 && code[:5] == "Digit" && code[5] >= '0' && code[5] <= '9':
		return uint16(code[5])
	case len(code) >= 2 && code[0] == 'F' && code[1] >= '1' && code[1] <= '9':
		n := 0
		for _, c := range code[1:] {
			if c < '0' || c > '9' {
				return 0
			}
			n = n*10 + int(c-'0')
		}
		if n >= 1 && n <= 12 {
			return uint16(0x70 + n - 1)
		}
		return 0
	}
	return namedVK[code]
}

var namedVK = map[string]uint16{
	"ControlLeft": 0xA2, "ControlRight": 0xA3, "ShiftLeft": 0xA0, "ShiftRight": 0xA1,
	"AltLeft": 0xA4, "AltRight": 0xA5, "MetaLeft": 0x5B, "MetaRight": 0x5C, "ContextMenu": 0x5D,
	"Escape": 0x1B, "Tab": 0x09, "Enter": 0x0D, "Space": 0x20, "Backspace": 0x08, "Delete": 0x2E,
	"Insert": 0x2D, "Home": 0x24, "End": 0x23, "PageUp": 0x21, "PageDown": 0x22,
	"ArrowLeft": 0x25, "ArrowUp": 0x26, "ArrowRight": 0x27, "ArrowDown": 0x28, "Pause": 0x13,
}

// maxCombo caps a shortcut's keys.
const maxCombo = 6

// inputSession is the keyboard and mouse of one controlling viewer. It
// remembers what is held down so a closed tab or lost connection never
// leaves a key or button stuck on the PC.
type inputSession struct {
	a       *Agent
	mu      sync.Mutex
	comboMu sync.Mutex
	locking atomic.Bool
	sassing atomic.Bool
	keys    map[string]keyDef
	buttons [5]bool
	errAt   time.Time
	replyAt time.Time
	// reply sends a message to this viewer's page (nil in tests).
	reply func(any)
}

// fail logs a shortcut that did not go through and tells the page.
func (s *inputSession) fail(err error) {
	s.a.logf("input shortcut: %v", err)
	if s.reply != nil {
		s.reply(proto.InputErr{Type: "err", Text: err.Error()})
	}
}

func newInputSession(a *Agent) *inputSession {
	return &inputSession{a: a, keys: map[string]keyDef{}}
}

func clampInt(v, lim int) int {
	if v > lim {
		return lim
	}
	if v < -lim {
		return -lim
	}
	return v
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func (s *inputSession) apply(c proto.Control) {
	in := s.a.input
	if in == nil {
		return
	}
	switch c.Input {
	case "combo":
		if len(c.Keys) == 0 || len(c.Keys) > maxCombo {
			return
		}
		keys := make([]keyDef, 0, len(c.Keys))
		for _, code := range c.Keys {
			k, ok := keyCodes[code]
			if !ok {
				s.fail(fmt.Errorf("unknown key %q", code))
				return
			}
			k.vk = virtualKey(code)
			keys = append(keys, k)
		}
		// Release anything still held (e.g. Alt from Alt+Tab or a stuck
		// mouse button) before firing the shortcut, and serialize combos
		// without holding s.mu during the key hold pause.
		s.release()
		s.comboMu.Lock()
		err := in.combo(keys)
		s.comboMu.Unlock()
		if err != nil {
			s.fail(err)
		}
		return
	case "lock":
		if !s.locking.CompareAndSwap(false, true) {
			return
		}
		defer s.locking.Store(false)
		s.release()
		if err := in.lock(); err != nil {
			s.fail(fmt.Errorf("锁屏失败：%w", err))
		}
		return
	case "sas":
		if !s.sassing.CompareAndSwap(false, true) {
			return
		}
		defer s.sassing.Store(false)
		s.release()
		if err := in.sas(); err != nil {
			s.fail(fmt.Errorf("Ctrl+Alt+Del 失败：%w", err))
		}
		return
	case "clip":
		if len(c.Text) > maxClip {
			return
		}
		if err := s.a.setClipboard(c.Text); err != nil {
			s.a.logf("input clip: %v", err)
		}
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	switch c.Input {
	case "m":
		err = in.moveAbs(clamp01(c.X), clamp01(c.Y), s.a.currentSource() == "gdigrab")
	case "r":
		err = in.moveRel(clampInt(c.DX, 4000), clampInt(c.DY, 4000))
	case "b":
		if c.B < 0 || c.B >= len(s.buttons) || s.buttons[c.B] == c.D {
			return
		}
		s.buttons[c.B] = c.D
		err = in.button(c.B, c.D)
	case "w":
		err = in.wheel(clampInt(c.DX, 12000), clampInt(c.DY, 12000))
	case "k":
		k, ok := keyCodes[c.Code]
		if !ok {
			return
		}
		if c.VK {
			k.vk, k.byVK = virtualKey(c.Code), true
		}
		if c.D {
			s.keys[c.Code] = k // repeats while held are sent again, like a keyboard
		} else {
			held, ok := s.keys[c.Code]
			if !ok {
				return
			}
			delete(s.keys, c.Code)
			k = held // let go the way it was pressed
		}
		if err = s.press(k, c.D); err != nil && k.byVK {
			s.fail(err)
			return
		}
	case "x":
		s.releaseLocked()
	}
	if err != nil {
		if time.Since(s.errAt) > 10*time.Second {
			s.errAt = time.Now()
			s.a.logf("input %s: %v", c.Input, err)
		}
		if s.reply != nil && time.Since(s.replyAt) > 5*time.Second {
			s.replyAt = time.Now()
			s.reply(proto.InputErr{Type: "err", Text: "无法控制这台电脑：" + err.Error()})
		}
	}
}

// press sends one key the way the page asked for it.
func (s *inputSession) press(k keyDef, down bool) error {
	if k.byVK && k.vk != 0 {
		return s.a.input.keyVK(k, down)
	}
	return s.a.input.key(k, down)
}

// release lets go of everything this viewer still holds.
func (s *inputSession) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked()
}

func (s *inputSession) releaseLocked() {
	in := s.a.input
	if in == nil {
		return
	}
	for code, k := range s.keys {
		_ = s.press(k, false)
		delete(s.keys, code)
	}
	for b, down := range s.buttons {
		if down {
			_ = in.button(b, false)
			s.buttons[b] = false
		}
	}
}
