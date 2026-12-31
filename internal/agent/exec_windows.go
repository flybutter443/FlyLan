//go:build windows

package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/flybutter443/FlyLan/internal/proto"
	"github.com/flybutter443/FlyLan/internal/winproc"
)

var (
	procEnumWindows              = user32.NewProc("EnumWindows")
	procIsWindowVisible          = user32.NewProc("IsWindowVisible")
	procGetWindowRect            = user32.NewProc("GetWindowRect")
	procGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	procShowWindow               = user32.NewProc("ShowWindow")
	procIsIconic                 = user32.NewProc("IsIconic")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procBringWindowToTop         = user32.NewProc("BringWindowToTop")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procMoveWindow               = user32.NewProc("MoveWindow")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procKeybdEvent               = user32.NewProc("keybd_event")
)

const (
	swShow        = 5
	swMinimize    = 6
	swRestore     = 9
	swMaximize    = 3
	wmClose       = 0x0010
	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpShowWindow = 0x0040
	hwndTopMost   = ^uintptr(0) // -1
	hwndNoTopMost = ^uintptr(1) // -2
	keyEventKeyUp = 0x0002
	vkMenu        = 0x12
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

func (a *Agent) handleExec(session string, req *proto.ExecReq) {
	if req == nil {
		a.post(proto.Message{Type: proto.TypeExec, Session: session, ExecResp: &proto.ExecResp{Error: "empty exec request"}})
		return
	}
	res, err := a.runExecPrimitive(req.Action, req.Params)
	if err != nil {
		a.post(proto.Message{Type: proto.TypeExec, Session: session, ExecResp: &proto.ExecResp{Error: err.Error()}})
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		a.post(proto.Message{Type: proto.TypeExec, Session: session, ExecResp: &proto.ExecResp{Error: err.Error()}})
		return
	}
	a.post(proto.Message{Type: proto.TypeExec, Session: session, ExecResp: &proto.ExecResp{Data: raw}})
}

func (a *Agent) runExecPrimitive(action string, rawParams json.RawMessage) (any, error) {
	switch action {
	case "ping":
		host, _ := os.Hostname()
		sw, sh := execScreenSize()
		return map[string]any{
			"ok":            true,
			"hostname":      host,
			"screen_width":  sw,
			"screen_height": sh,
			"agent_version": Version,
		}, nil

	case "snap":
		var p struct {
			Region []int `json:"region"`
		}
		_ = json.Unmarshal(rawParams, &p)
		return execSnapPNG(p.Region)

	case "pixel":
		var p struct {
			X         int    `json:"x"`
			Y         int    `json:"y"`
			Color     string `json:"color"`
			Tolerance int    `json:"tolerance"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return execCheckPixel(p.X, p.Y, p.Color, p.Tolerance)

	case "input":
		if a.cfg.NoControl || a.input == nil {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		return execInput(a.input, rawParams)

	case "process":
		var p struct {
			Action        string `json:"action"`
			ProcessName   string `json:"process_name"`
			MatchMode     string `json:"match_mode"`
			ActionIfFound string `json:"action_if_found"`
		}
		_ = json.Unmarshal(rawParams, &p)
		if p.Action == "list" {
			return map[string]any{"ok": true, "processes": execListProcesses()}, nil
		}
		if p.ActionIfFound == "kill" && a.cfg.NoControl {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		return execCheckProcess(p.ProcessName, p.MatchMode, p.ActionIfFound)

	case "window":
		var p struct {
			Action       string `json:"action"`
			TitleKeyword string `json:"title_keyword"`
			WinAction    string `json:"win_action"`
			MatchBy      string `json:"match_by"`
			X            *int   `json:"x"`
			Y            *int   `json:"y"`
			Width        *int   `json:"width"`
			Height       *int   `json:"height"`
		}
		_ = json.Unmarshal(rawParams, &p)
		if p.Action == "list" {
			return map[string]any{"ok": true, "windows": execListWindows()}, nil
		}
		if a.cfg.NoControl && p.WinAction != "is_foreground" {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		return execControlWindow(p.TitleKeyword, p.WinAction, p.MatchBy, p.X, p.Y, p.Width, p.Height)

	case "launch":
		if a.cfg.NoControl {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		var p struct {
			Target string `json:"target"`
			Args   string `json:"args"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return execLaunch(p.Target, p.Args)

	case "command":
		if a.cfg.NoControl {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		var p struct {
			Command string  `json:"command"`
			Timeout float64 `json:"timeout"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return execCommand(p.Command, p.Timeout)

	case "clipboard":
		var p struct {
			Mode string `json:"mode"`
			Text string `json:"text"`
		}
		_ = json.Unmarshal(rawParams, &p)
		if p.Mode == "write" {
			if a.cfg.NoControl {
				return nil, errors.New("这台电脑未开启远程控制权限")
			}
			if err := writeClipboard(p.Text); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "text": p.Text}, nil
		}
		txt, err := readClipboard()
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "text": txt}, nil

	case "file":
		var p struct {
			Action          string `json:"action"`
			Mode            string `json:"mode"`
			FilePath        string `json:"file_path"`
			Content         string `json:"content"`
			ParseMode       string `json:"parse_mode"`
			LineIndex       int    `json:"line_index"`
			StripWhitespace *bool  `json:"strip_whitespace"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if p.Action == "rw" && p.Mode != "read" && a.cfg.NoControl {
			return nil, errors.New("这台电脑未开启远程控制权限")
		}
		stripWS := true
		if p.StripWhitespace != nil {
			stripWS = *p.StripWhitespace
		}
		return execFile(p.Action, p.Mode, p.FilePath, p.Content, p.ParseMode, p.LineIndex, stripWS)
	}
	return nil, fmt.Errorf("unknown exec action: %s", action)
}

func execScreenSize() (int, int) {
	var w, h int
	onDesk(func() {
		hdc, _, _ := procGetDC.Call(0)
		if hdc != 0 {
			defer procReleaseDC.Call(0, hdc)
			wc, _, _ := procGetDeviceCaps.Call(hdc, capHorzRes)
			hc, _, _ := procGetDeviceCaps.Call(hdc, capVertRes)
			w, h = int(wc), int(hc)
		}
		if w <= 0 || h <= 0 {
			sw, _, _ := procGetSystemMetrics.Call(0)
			sh, _, _ := procGetSystemMetrics.Call(1)
			w, h = int(sw), int(sh)
		}
	})
	return w, h
}

func execSnapPNG(region []int) (map[string]any, error) {
	var bgra []byte
	var sw, sh int
	var capErr error
	onDesk(func() {
		bgra, sw, sh, capErr = grabDesktopBGRA()
	})
	if capErr != nil {
		return nil, capErr
	}
	x0, y0, cw, ch := 0, 0, sw, sh
	if len(region) == 4 {
		x0, y0, cw, ch = region[0], region[1], region[2], region[3]
		if x0 < 0 {
			x0 = 0
		}
		if y0 < 0 {
			y0 = 0
		}
		if x0 >= sw {
			x0 = sw - 1
		}
		if y0 >= sh {
			y0 = sh - 1
		}
		if x0+cw > sw {
			cw = sw - x0
		}
		if y0+ch > sh {
			ch = sh - y0
		}
		if cw <= 0 || ch <= 0 {
			return nil, errors.New("invalid snap region")
		}
	}
	img := image.NewRGBA(image.Rect(0, 0, cw, ch))
	for row := 0; row < ch; row++ {
		srcOff := ((y0+row)*sw + x0) * 4
		dstOff := row * img.Stride
		for col := 0; col < cw; col++ {
			s := srcOff + col*4
			d := dstOff + col*4
			img.Pix[d+0] = bgra[s+2]
			img.Pix[d+1] = bgra[s+1]
			img.Pix[d+2] = bgra[s+0]
			img.Pix[d+3] = 0xff
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":      true,
		"png_b64": base64.StdEncoding.EncodeToString(buf.Bytes()),
		"left":    x0,
		"top":     y0,
		"width":   cw,
		"height":  ch,
	}, nil
}

func execCheckPixel(x, y int, colorHex string, tol int) (map[string]any, error) {
	h := strings.TrimPrefix(strings.TrimSpace(colorHex), "#")
	if len(h) != 6 {
		return nil, fmt.Errorf("invalid hex color: %s", colorHex)
	}
	tr, err1 := strconv.ParseInt(h[0:2], 16, 32)
	tg, err2 := strconv.ParseInt(h[2:4], 16, 32)
	tb, err3 := strconv.ParseInt(h[4:6], 16, 32)
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, fmt.Errorf("invalid hex color: %s", colorHex)
	}
	var bgra []byte
	var sw, sh int
	var capErr error
	onDesk(func() {
		bgra, sw, sh, capErr = grabDesktopBGRA()
	})
	if capErr != nil {
		return nil, capErr
	}
	if x < 0 || y < 0 || x >= sw || y >= sh {
		return nil, fmt.Errorf("pixel (%d,%d) out of screen (%dx%d)", x, y, sw, sh)
	}
	off := (y*sw + x) * 4
	b, g, r := int(bgra[off]), int(bgra[off+1]), int(bgra[off+2])
	absDiff := func(a, b int) int {
		if a > b {
			return a - b
		}
		return b - a
	}
	matched := absDiff(r, int(tr)) <= tol && absDiff(g, int(tg)) <= tol && absDiff(b, int(tb)) <= tol
	return map[string]any{
		"ok":      true,
		"matched": matched,
		"actual":  fmt.Sprintf("#%02X%02X%02X", r, g, b),
		"target":  "#" + strings.ToUpper(h),
	}, nil
}

func execMoveToPixel(inj injector, x, y int) error {
	sw, sh := execScreenSize()
	if sw <= 1 || sh <= 1 {
		return errors.New("screen size unavailable")
	}
	nx := float64(x) / float64(sw-1)
	ny := float64(y) / float64(sh-1)
	if nx < 0 {
		nx = 0
	} else if nx > 1 {
		nx = 1
	}
	if ny < 0 {
		ny = 0
	} else if ny > 1 {
		ny = 1
	}
	return inj.moveAbs(nx, ny, false)
}

func execKeyNameToDef(k string) (keyDef, bool) {
	k = strings.ToLower(strings.TrimSpace(k))
	aliases := map[string]string{
		"ctrl": "ControlLeft", "control": "ControlLeft", "lctrl": "ControlLeft", "rctrl": "ControlRight",
		"shift": "ShiftLeft", "lshift": "ShiftLeft", "rshift": "ShiftRight",
		"alt": "AltLeft", "lalt": "AltLeft", "ralt": "AltRight",
		"win": "MetaLeft", "meta": "MetaLeft", "super": "MetaLeft",
		"enter": "Enter", "return": "Enter", "esc": "Escape", "escape": "Escape",
		"tab": "Tab", "space": "Space", "backspace": "Backspace", "del": "Delete", "delete": "Delete",
		"up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
		"home": "Home", "end": "End", "pageup": "PageUp", "pagedown": "PageDown", "insert": "Insert",
		"-": "Minus", "=": "Equal", "[": "BracketLeft", "]": "BracketRight", "\\": "Backslash",
		";": "Semicolon", "'": "Quote", "`": "Backquote", ",": "Comma", ".": "Period", "/": "Slash",
	}
	code, ok := aliases[k]
	if !ok {
		if len(k) == 1 && k[0] >= 'a' && k[0] <= 'z' {
			code = "Key" + strings.ToUpper(k)
		} else if len(k) == 1 && k[0] >= '0' && k[0] <= '9' {
			code = "Digit" + k
		} else if strings.HasPrefix(k, "f") && len(k) <= 3 {
			code = strings.ToUpper(k)
		} else {
			code = k
		}
	}
	def, found := keyCodes[code]
	if !found {
		return keyDef{}, false
	}
	def.vk = virtualKey(code)
	return def, true
}

func execInput(inj injector, raw json.RawMessage) (map[string]any, error) {
	var p struct {
		Action     string  `json:"action"`
		X          *int    `json:"x"`
		Y          *int    `json:"y"`
		StartX     int     `json:"start_x"`
		StartY     int     `json:"start_y"`
		EndX       int     `json:"end_x"`
		EndY       int     `json:"end_y"`
		Button     string  `json:"button"`
		Clicks     int     `json:"clicks"`
		Amount     int     `json:"amount"`
		Keys       string  `json:"keys"`
		Presses    int     `json:"presses"`
		Interval   float64 `json:"interval"`
		Text       string  `json:"text"`
		Mode       string  `json:"mode"`
		PressEnter bool    `json:"press_enter"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}

	btnIdx := func(b string) int {
		switch strings.ToLower(b) {
		case "right":
			return 2
		case "middle":
			return 1
		default:
			return 0
		}
	}

	switch p.Action {
	case "mouse_move":
		if p.X == nil || p.Y == nil {
			return nil, errors.New("missing x/y")
		}
		if err := execMoveToPixel(inj, *p.X, *p.Y); err != nil {
			return nil, err
		}
	case "mouse_click":
		if p.X != nil && p.Y != nil {
			if err := execMoveToPixel(inj, *p.X, *p.Y); err != nil {
				return nil, err
			}
			time.Sleep(25 * time.Millisecond)
		}
		b := btnIdx(p.Button)
		clicks := p.Clicks
		if clicks < 1 {
			clicks = 1
		}
		for i := 0; i < clicks; i++ {
			if err := inj.button(b, true); err != nil {
				return nil, err
			}
			time.Sleep(20 * time.Millisecond)
			if err := inj.button(b, false); err != nil {
				return nil, err
			}
			if i < clicks-1 {
				time.Sleep(55 * time.Millisecond)
			}
		}
	case "mouse_drag":
		if err := execMoveToPixel(inj, p.StartX, p.StartY); err != nil {
			return nil, err
		}
		time.Sleep(30 * time.Millisecond)
		b := btnIdx(p.Button)
		if err := inj.button(b, true); err != nil {
			return nil, err
		}
		steps := 10
		for i := 1; i <= steps; i++ {
			ix := p.StartX + (p.EndX-p.StartX)*i/steps
			iy := p.StartY + (p.EndY-p.StartY)*i/steps
			_ = execMoveToPixel(inj, ix, iy)
			time.Sleep(25 * time.Millisecond)
		}
		if err := inj.button(b, false); err != nil {
			return nil, err
		}
	case "mouse_scroll":
		if p.X != nil && p.Y != nil {
			_ = execMoveToPixel(inj, *p.X, *p.Y)
			time.Sleep(20 * time.Millisecond)
		}
		if err := inj.wheel(0, p.Amount); err != nil {
			return nil, err
		}
	case "key_press":
		parts := strings.Split(strings.ReplaceAll(p.Keys, " ", ""), "+")
		var defs []keyDef
		for _, part := range parts {
			if part == "" {
				continue
			}
			if d, ok := execKeyNameToDef(part); ok {
				defs = append(defs, d)
			}
		}
		if len(defs) == 0 {
			return nil, fmt.Errorf("unknown keys: %s", p.Keys)
		}
		presses := p.Presses
		if presses < 1 {
			presses = 1
		}
		iv := time.Duration(p.Interval * float64(time.Second))
		for i := 0; i < presses; i++ {
			if err := inj.combo(defs); err != nil {
				return nil, err
			}
			if i < presses-1 && iv > 0 {
				time.Sleep(iv)
			}
		}
	case "type_text":
		oldClip, _ := readClipboard()
		if err := writeClipboard(p.Text); err != nil {
			return nil, err
		}
		time.Sleep(40 * time.Millisecond)
		ctrl, _ := execKeyNameToDef("ctrl")
		vKey, _ := execKeyNameToDef("v")
		if err := inj.combo([]keyDef{ctrl, vKey}); err != nil {
			return nil, err
		}
		time.Sleep(60 * time.Millisecond)
		if oldClip != "" {
			_ = writeClipboard(oldClip)
		}
		if p.PressEnter {
			enter, _ := execKeyNameToDef("enter")
			time.Sleep(30 * time.Millisecond)
			_ = inj.combo([]keyDef{enter})
		}
	default:
		return nil, fmt.Errorf("unknown input action: %s", p.Action)
	}
	return map[string]any{"ok": true, "done": true}, nil
}

type execProcEntry struct {
	Name  string `json:"name"`
	PIDs  []int  `json:"pids"`
	Count int    `json:"count"`
}

func execListProcesses() []execProcEntry {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	byKey := map[string]*execProcEntry{}
	if err := windows.Process32First(snap, &pe); err == nil {
		for {
			name := strings.TrimSpace(windows.UTF16ToString(pe.ExeFile[:]))
			pid := int(pe.ProcessID)
			if name != "" && pid > 4 {
				k := strings.ToLower(name)
				if cur, ok := byKey[k]; ok {
					cur.PIDs = append(cur.PIDs, pid)
					cur.Count++
				} else {
					byKey[k] = &execProcEntry{Name: name, PIDs: []int{pid}, Count: 1}
				}
			}
			if err := windows.Process32Next(snap, &pe); err != nil {
				break
			}
		}
	}
	out := make([]execProcEntry, 0, len(byKey))
	for _, v := range byKey {
		out = append(out, *v)
	}
	return out
}

func execCheckProcess(name, matchMode, actionIfFound string) (map[string]any, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return map[string]any{"ok": true, "exists": false, "pids": []int{}, "name": ""}, nil
	}
	targetExe := target
	if !strings.HasSuffix(targetExe, ".exe") {
		targetExe += ".exe"
	}
	var pids []int
	matchedName := ""
	for _, pr := range execListProcesses() {
		pn := strings.ToLower(pr.Name)
		hit := pn == target || pn == targetExe
		if matchMode == "contains" {
			hit = strings.Contains(pn, target)
		}
		if hit {
			pids = append(pids, pr.PIDs...)
			if matchedName == "" {
				matchedName = pr.Name
			}
		}
	}
	if len(pids) == 0 {
		return map[string]any{"ok": true, "exists": false, "pids": []int{}, "name": ""}, nil
	}
	if actionIfFound == "kill" {
		for _, pid := range pids {
			c := exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid))
			c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			_ = c.Run()
		}
	}
	return map[string]any{
		"ok":     true,
		"exists": true,
		"pids":   pids,
		"pid":    pids[0],
		"name":   matchedName,
		"count":  len(pids),
	}, nil
}

type execWinEntry struct {
	HWND        uintptr `json:"hwnd"`
	Title       string  `json:"title"`
	PID         int     `json:"pid"`
	ProcessName string  `json:"process_name"`
	X           int     `json:"x"`
	Y           int     `json:"y"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
}

func execListWindows() []execWinEntry {
	pidName := map[int]string{}
	for _, pr := range execListProcesses() {
		for _, pid := range pr.PIDs {
			pidName[pid] = pr.Name
		}
	}
	var list []execWinEntry
	onDesk(func() {
		cb := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
			vis, _, _ := procIsWindowVisible.Call(hwnd)
			if vis == 0 {
				return 1
			}
			buf := make([]uint16, 256)
			n, _, _ := procGetWindowText.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			if n == 0 {
				return 1
			}
			title := strings.TrimSpace(windows.UTF16ToString(buf[:n]))
			if title == "" {
				return 1
			}
			var r winRect
			procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
			w, h := int(r.Right-r.Left), int(r.Bottom-r.Top)
			if w <= 0 || h <= 0 {
				return 1
			}
			var pid uint32
			procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			list = append(list, execWinEntry{
				HWND:        hwnd,
				Title:       title,
				PID:         int(pid),
				ProcessName: pidName[int(pid)],
				X:           int(r.Left),
				Y:           int(r.Top),
				Width:       w,
				Height:      h,
			})
			return 1
		})
		procEnumWindows.Call(cb, 0)
	})
	return list
}

func execControlWindow(kw, action, matchBy string, x, y, w, h *int) (map[string]any, error) {
	kwLow := strings.ToLower(strings.TrimSpace(kw))
	if kwLow == "" {
		return map[string]any{"ok": true, "found": false, "title": ""}, nil
	}
	kwExe := kwLow
	if !strings.HasSuffix(kwExe, ".exe") {
		kwExe += ".exe"
	}
	var target *execWinEntry
	wins := execListWindows()
	for i := range wins {
		item := &wins[i]
		hit := false
		if matchBy == "process" {
			pn := strings.ToLower(item.ProcessName)
			hit = pn != "" && (pn == kwLow || pn == kwExe || strings.Contains(pn, kwLow))
		} else {
			hit = strings.Contains(strings.ToLower(item.Title), kwLow)
		}
		if hit {
			target = item
			break
		}
	}
	if target == nil {
		return map[string]any{"ok": true, "found": false, "title": ""}, nil
	}
	hwnd := target.HWND
	if action == "is_foreground" {
		var isFG bool
		onDesk(func() {
			fg, _, _ := procGetForegroundWindow.Call()
			isFG = (fg == hwnd)
		})
		return map[string]any{"ok": true, "found": isFG, "title": target.Title, "hwnd": hwnd, "is_foreground": isFG}, nil
	}

	onDesk(func() {
		switch action {
		case "activate", "topmost":
			ic, _, _ := procIsIconic.Call(hwnd)
			if ic != 0 {
				procShowWindow.Call(hwnd, swRestore)
			} else {
				procShowWindow.Call(hwnd, swShow)
			}
			procKeybdEvent.Call(vkMenu, 0, 0, 0)
			procKeybdEvent.Call(vkMenu, 0, keyEventKeyUp, 0)
			r, _, _ := procSetForegroundWindow.Call(hwnd)
			if r == 0 {
				procBringWindowToTop.Call(hwnd)
			}
			if action == "topmost" {
				procSetWindowPos.Call(hwnd, hwndTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
			}
		case "untopmost":
			procSetWindowPos.Call(hwnd, hwndNoTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize)
		case "maximize":
			procShowWindow.Call(hwnd, swMaximize)
		case "minimize":
			procShowWindow.Call(hwnd, swMinimize)
		case "restore":
			procShowWindow.Call(hwnd, swRestore)
		case "move_resize":
			nx, ny, nw, nh := target.X, target.Y, target.Width, target.Height
			if x != nil {
				nx = *x
			}
			if y != nil {
				ny = *y
			}
			if w != nil {
				nw = *w
			}
			if h != nil {
				nh = *h
			}
			procShowWindow.Call(hwnd, swRestore)
			procMoveWindow.Call(hwnd, uintptr(nx), uintptr(ny), uintptr(nw), uintptr(nh), 1)
		case "close":
			procPostMessageW.Call(hwnd, wmClose, 0, 0)
		}
	})
	return map[string]any{"ok": true, "found": true, "title": target.Title, "hwnd": hwnd}, nil
}

func execLaunch(target, args string) (map[string]any, error) {
	target = strings.TrimSpace(target)
	args = strings.TrimSpace(args)
	if target == "" {
		return nil, errors.New("启动目标不能为空")
	}
	// Under Windows service, start inside the logged-in user's interactive desktop session.
	if serviceChild {
		tok, err := userToken()
		if err == nil {
			defer tok.Close()
			var env *uint16
			if windows.CreateEnvironmentBlock(&env, tok, false) == nil {
				defer windows.DestroyEnvironmentBlock(env)
			}
			exePath := target
			var cmdArgs []string
			dir := filepath.Dir(target)
			if strings.HasPrefix(strings.ToLower(target), "http://") || strings.HasPrefix(strings.ToLower(target), "https://") || !strings.HasSuffix(strings.ToLower(target), ".exe") {
				exePath = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
				if args != "" {
					cmdArgs = []string{"/c", "start", "", target, args}
				} else {
					cmdArgs = []string{"/c", "start", "", target}
				}
				dir = ""
			} else if args != "" {
				cmdArgs = strings.Fields(args)
			}
			p, err := winproc.Start(winproc.Options{
				Token:   tok,
				Exe:     exePath,
				Args:    cmdArgs,
				Dir:     dir,
				Desktop: `winsta0\default`,
				Env:     env,
				Visible: true,
			})
			if err != nil {
				return nil, err
			}
			p.Close()
			return map[string]any{"ok": true}, nil
		}
	}
	// Task / direct user session fallback
	cmdLine := fmt.Sprintf(`start "" "%s"`, target)
	if args != "" {
		cmdLine = fmt.Sprintf(`start "" "%s" %s`, target, args)
	}
	c := exec.Command("cmd.exe", "/c", cmdLine)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := c.Start(); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func execCommand(command string, timeoutSec float64) (map[string]any, error) {
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()
	c := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", command)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := c.CombinedOutput()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = 1
		}
	}
	return map[string]any{"ok": true, "returncode": rc, "output": strings.TrimSpace(string(out))}, nil
}

func execFile(action, mode, filePath, content, parseMode string, lineIdx int, stripWS bool) (map[string]any, error) {
	p := strings.TrimSpace(filePath)
	if p == "" {
		return nil, errors.New("文件路径不能为空")
	}
	if !filepath.IsAbs(p) {
		if exe, err := os.Executable(); err == nil {
			p = filepath.Join(filepath.Dir(exe), p)
		}
	}
	if action == "rw" {
		switch mode {
		case "read":
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			s := strings.TrimPrefix(string(b), "\xef\xbb\xbf")
			return map[string]any{"ok": true, "content": s}, nil
		case "write":
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "content": content}, nil
		case "append":
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				return nil, err
			}
			_, err = f.WriteString(content + "\n")
			_ = f.Close()
			if err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "content": content}, nil
		}
		return nil, fmt.Errorf("unsupported file mode: %s", mode)
	}

	b, err := os.ReadFile(p)
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("未找到外部 TXT: %s", p), "path": p}, nil
	}
	text := strings.TrimPrefix(string(b), "\xef\xbb\xbf")
	linesRaw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	switch parseMode {
	case "line":
		var lines []string
		for _, ln := range linesRaw {
			if stripWS {
				ln = strings.TrimSpace(ln)
				if ln == "" {
					continue
				}
			}
			lines = append(lines, ln)
		}
		if lineIdx < 1 || lineIdx > len(lines) {
			return map[string]any{"ok": false, "error": fmt.Sprintf("第 %d 行超出范围（共 %d 行）", lineIdx, len(lines)), "path": p}, nil
		}
		return map[string]any{"ok": true, "value": lines[lineIdx-1], "path": p, "line_count": len(lines), "index": lineIdx}, nil
	case "kv":
		kv := map[string]string{}
		var keys []string
		for _, rawLn := range linesRaw {
			ln := strings.TrimSpace(rawLn)
			if ln == "" || strings.HasPrefix(ln, "#") || strings.HasPrefix(ln, "//") {
				continue
			}
			sep := ""
			if strings.Contains(ln, "=") {
				sep = "="
			} else if strings.Contains(ln, ":") {
				sep = ":"
			} else if strings.Contains(ln, "：") {
				sep = "："
			}
			if sep == "" {
				continue
			}
			k, v, _ := strings.Cut(ln, sep)
			k = strings.TrimSpace(k)
			if stripWS {
				v = strings.TrimSpace(v)
			}
			if k != "" {
				if _, exists := kv[k]; !exists {
					keys = append(keys, k)
				}
				kv[k] = v
			}
		}
		return map[string]any{"ok": len(kv) > 0, "kv": kv, "keys": keys, "path": p}, nil
	default:
		val := text
		if stripWS {
			val = strings.TrimSpace(val)
		}
		return map[string]any{"ok": true, "value": val, "path": p, "line_count": len(linesRaw)}, nil
	}
}
