//go:build windows

package agent

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	procSendInput        = windows.NewLazySystemDLL("user32.dll").NewProc("SendInput")
	procGetAsyncKeyState = windows.NewLazySystemDLL("user32.dll").NewProc("GetAsyncKeyState")
)

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseXDown       = 0x0080
	mouseXUp         = 0x0100
	mouseWheel       = 0x0800
	mouseHWheel      = 0x1000
	mouseVirtualDesk = 0x4000
	mouseAbsolute    = 0x8000

	keyExtended = 0x0001
	keyUp       = 0x0002
	keyScanCode = 0x0008
)

// mouseInputW and keyInputW are INPUT for amd64: a DWORD type, padding,
// then the union (40 bytes in all).
type mouseInputW struct {
	typ       uint32
	_         uint32
	dx, dy    int32
	mouseData uint32
	flags     uint32
	time      uint32
	_         uint32
	extra     uintptr
}

type keyInputW struct {
	typ   uint32
	_     uint32
	vk    uint16
	scan  uint16
	flags uint32
	time  uint32
	_     uint32
	extra uintptr
	_     [8]byte
}

func newInjector() injector { return winInput{} }

const inputSupported = true

type winInput struct{}

func sendInput(p unsafe.Pointer, size uintptr) error {
	var n uintptr
	var err error
	onDesk(func() { n, _, err = procSendInput.Call(1, uintptr(p), size) })
	if n != 1 {
		// Fails while a UAC prompt or the lock screen (secure desktop) is
		// up, unless the agent runs as the Windows service.
		return fmt.Errorf("SendInput: %v", err)
	}
	return nil
}

func (winInput) mouse(dx, dy int32, data, flags uint32) error {
	in := mouseInputW{typ: inputMouse, dx: dx, dy: dy, mouseData: data, flags: flags}
	return sendInput(unsafe.Pointer(&in), unsafe.Sizeof(in))
}

func (w winInput) moveAbs(x, y float64, virtual bool) error {
	flags := uint32(mouseMove | mouseAbsolute)
	if virtual {
		flags |= mouseVirtualDesk
	}
	return w.mouse(int32(x*65535+0.5), int32(y*65535+0.5), 0, flags)
}

func (w winInput) moveRel(dx, dy int) error {
	return w.mouse(int32(dx), int32(dy), 0, mouseMove)
}

func (w winInput) button(b int, down bool) error {
	var flags, data uint32
	switch b {
	case 0:
		flags = pick(down, mouseLeftDown, mouseLeftUp)
	case 1:
		flags = pick(down, mouseMiddleDown, mouseMiddleUp)
	case 2:
		flags = pick(down, mouseRightDown, mouseRightUp)
	case 3, 4:
		flags = pick(down, mouseXDown, mouseXUp)
		data = uint32(b - 2) // XBUTTON1 = back, XBUTTON2 = forward
	default:
		return nil
	}
	return w.mouse(0, 0, data, flags)
}

func pick(c bool, a, b uint32) uint32 {
	if c {
		return a
	}
	return b
}

func (w winInput) wheel(dx, dy int) error {
	if dy != 0 {
		if err := w.mouse(0, 0, uint32(int32(dy)), mouseWheel); err != nil {
			return err
		}
	}
	if dx != 0 {
		return w.mouse(0, 0, uint32(int32(dx)), mouseHWheel)
	}
	return nil
}

func (winInput) key(k keyDef, down bool) error {
	in := keyInputW{typ: inputKeyboard}
	if k.vk != 0 {
		in.vk = k.vk
	} else {
		in.scan = k.sc
		in.flags = keyScanCode
		if k.ext {
			in.flags |= keyExtended
		}
	}
	if !down {
		in.flags |= keyUp
	}
	return sendInput(unsafe.Pointer(&in), unsafe.Sizeof(in))
}

// vkInput is one key event by virtual key with its scan code (no
// KEYEVENTF_SCANCODE): what a real keyboard driver hands Windows, so
// hotkeys like Win+D and Ctrl+Shift+Esc fire.
func vkInput(k keyDef, down bool) keyInputW {
	in := keyInputW{typ: inputKeyboard, vk: k.vk, scan: k.sc}
	if k.vk == 0 {
		in.flags = keyScanCode // no virtual key known: scan code alone
	}
	if k.ext {
		in.flags |= keyExtended
	}
	if !down {
		in.flags |= keyUp
	}
	return in
}

func (winInput) keyVK(k keyDef, down bool) error {
	if k.vk == 0 {
		return winInput{}.key(k, down)
	}
	in := vkInput(k, down)
	return sendInput(unsafe.Pointer(&in), unsafe.Sizeof(in))
}

// comboHold is how long a shortcut stays held down before release: Windows
// shell hotkeys (Win+D, Win+Tab, Ctrl+Shift+Esc) and fullscreen apps often
// miss an instant 0 ms down+up batch.
const comboHold = 40 * time.Millisecond

func sendKeyBatch(ins []keyInputW) (uintptr, error) {
	if len(ins) == 0 {
		return 0, nil
	}
	var n uintptr
	var err error
	onDesk(func() {
		n, _, err = procSendInput.Call(uintptr(len(ins)), uintptr(unsafe.Pointer(&ins[0])), unsafe.Sizeof(ins[0]))
	})
	if int(n) != len(ins) {
		return n, fmt.Errorf("SendInput 只发出了 %d/%d 个按键: %v", n, len(ins), err)
	}
	return n, nil
}

// stuckModifiers checks whether any Windows modifier key is currently down
// on the PC and sends a KEYUP for it before a shortcut fires, so a stray
// held Alt/Ctrl/Shift/Win never turns Win+D into Alt+Win+D.
func releaseStuckModifiers() {
	mods := []keyDef{
		{vk: 0xA2, sc: 0x1D},            // ControlLeft
		{vk: 0xA3, sc: 0x1D, ext: true}, // ControlRight
		{vk: 0xA0, sc: 0x2A},            // ShiftLeft
		{vk: 0xA1, sc: 0x36},            // ShiftRight
		{vk: 0xA4, sc: 0x38},            // AltLeft
		{vk: 0xA5, sc: 0x38, ext: true}, // AltRight
		{vk: 0x5B, sc: 0x5B, ext: true}, // MetaLeft
		{vk: 0x5C, sc: 0x5C, ext: true}, // MetaRight
	}
	var ups []keyInputW
	onDesk(func() {
		for _, m := range mods {
			r, _, _ := procGetAsyncKeyState.Call(uintptr(m.vk))
			if r&0x8000 != 0 {
				ups = append(ups, vkInput(m, false))
			}
		}
	})
	if len(ups) > 0 {
		_, _ = sendKeyBatch(ups)
	}
}

func comboHasVKs(keys []keyDef, want ...uint16) bool {
	if len(keys) != len(want) {
		return false
	}
	for i, w := range want {
		if keys[i].vk != w {
			return false
		}
	}
	return true
}

// tryDirectShortcut launches Task Manager (Ctrl+Shift+Esc) or File Explorer
// (Win+E) directly on the logged-in user's desktop, bypassing SendInput so
// fullscreen games and kernel anti-cheat drivers cannot swallow the rescue
// shortcut. Returns true when launched directly; false falls back to keys.
func tryDirectShortcut(keys []keyDef) bool {
	var exe string
	var elevate bool
	switch {
	case comboHasVKs(keys, 0xA2, 0xA0, 0x1B): // Ctrl+Shift+Esc
		sysDir, err := windows.GetSystemDirectory()
		if err != nil {
			return false
		}
		exe, elevate = filepath.Join(sysDir, "Taskmgr.exe"), true
	case comboHasVKs(keys, 0x5B, 'E'): // Win+E
		winDir, err := windows.GetWindowsDirectory()
		if err != nil {
			return false
		}
		exe, elevate = filepath.Join(winDir, "explorer.exe"), false
	default:
		return false
	}
	if serviceChild {
		if d := inputDesktop(); d != "" && !strings.EqualFold(d, "Default") {
			return false
		}
		return startAppAsUser(exe, elevate) == nil
	}
	cmd := exec.Command(exe)
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}

// combo launches direct Windows helpers when possible (Task Manager, File
// Explorer) and otherwise presses the shortcut by virtual key, holds it
// briefly so shell hotkeys register, and releases in reverse order.
func (winInput) combo(keys []keyDef) error {
	if tryDirectShortcut(keys) {
		return nil
	}
	releaseStuckModifiers()
	downs := make([]keyInputW, len(keys))
	ups := make([]keyInputW, len(keys))
	for i, k := range keys {
		downs[i] = vkInput(k, true)
		ups[len(keys)-1-i] = vkInput(k, false)
	}
	n, err := sendKeyBatch(downs)
	if err != nil {
		if n > 0 {
			_, _ = sendKeyBatch(ups)
		}
		return err
	}
	time.Sleep(comboHold)
	if _, uerr := sendKeyBatch(ups); uerr != nil {
		return uerr
	}
	return nil
}

var (
	procLockWorkStation = windows.NewLazySystemDLL("user32.dll").NewProc("LockWorkStation")
	procSendSAS         = windows.NewLazySystemDLL("sas.dll").NewProc("SendSAS")
)

// lock locks the PC. Under the service the agent is SYSTEM, not the user,
// so a short helper (-lock) does it as the logged-in user.
func (winInput) lock() error {
	if serviceChild {
		tok, err := userToken()
		if err != nil {
			return errors.New("当前没有用户登录，无需锁屏")
		}
		defer tok.Close()
		_, err = runAsUser(tok, "-lock")
		return err
	}
	return LockHelper()
}

// LockHelper is the -lock helper: lock this user's session.
func LockHelper() error {
	if r, _, err := procLockWorkStation.Call(); r == 0 {
		return fmt.Errorf("LockWorkStation: %v", err)
	}
	return nil
}

// sas sends Ctrl+Alt+Del. Under the Windows service, the Session 1 child
// asks the Session 0 service process over its SYSTEM-only named pipe,
// because Windows ignores SendSAS(FALSE) from non-service child processes.
func (winInput) sas() error {
	if !serviceChild {
		return errors.New("Ctrl+Alt+Del 需要被控端以系统服务方式运行")
	}
	if sasPipeName != "" {
		return requestSASFromService(sasPipeName)
	}
	if err := allowSoftwareSAS(); err != nil {
		return fmt.Errorf("SoftwareSASGeneration policy: %w", err)
	}
	if err := procSendSAS.Find(); err != nil {
		return err
	}
	_, _, _ = procSendSAS.Call(0) // fallback when started by an older service
	return nil
}

func requestSASFromService(pipeName string) error {
	p, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return err
	}
	var h windows.Handle
	deadline := time.Now().Add(3 * time.Second)
	for {
		h, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return fmt.Errorf("连接系统服务失败: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer windows.CloseHandle(h)

	if err := pipeWriteTimeout(h, []byte("sas\n"), 3*time.Second); err != nil {
		return fmt.Errorf("发送 Ctrl+Alt+Del 请求失败: %w", err)
	}
	resp, err := pipeReadTimeout(h, 256, 5*time.Second)
	if err != nil {
		return fmt.Errorf("等待系统服务响应失败: %w", err)
	}
	line := strings.TrimSpace(string(resp))
	if line == "ok" {
		return nil
	}
	if msg, ok := strings.CutPrefix(line, "err:"); ok {
		return errors.New(strings.TrimSpace(msg))
	}
	return fmt.Errorf("系统服务返回异常: %q", line)
}

func pipeWriteTimeout(h windows.Handle, data []byte, d time.Duration) error {
	evt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(evt)
	ov := &windows.Overlapped{HEvent: evt}
	var n uint32
	err = windows.WriteFile(h, data, &n, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		w, werr := windows.WaitForSingleObject(evt, uint32(d/time.Millisecond))
		if werr != nil || w != windows.WAIT_OBJECT_0 {
			_ = windows.CancelIoEx(h, ov)
			return errors.New("timeout")
		}
		err = windows.GetOverlappedResult(h, ov, &n, true)
	}
	return err
}

func pipeReadTimeout(h windows.Handle, max int, d time.Duration) ([]byte, error) {
	evt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(evt)
	buf := make([]byte, max)
	ov := &windows.Overlapped{HEvent: evt}
	var n uint32
	err = windows.ReadFile(h, buf, &n, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		w, werr := windows.WaitForSingleObject(evt, uint32(d/time.Millisecond))
		if werr != nil || w != windows.WAIT_OBJECT_0 {
			_ = windows.CancelIoEx(h, ov)
			return nil, errors.New("timeout")
		}
		err = windows.GetOverlappedResult(h, ov, &n, true)
	}
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return nil, err
	}
	return buf[:n], nil
}

func allowSoftwareSAS() error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("SoftwareSASGeneration")
	if err == nil && (v == 1 || v == 3) {
		return nil
	}
	want := uint32(1) // services
	if err == nil && v == 2 {
		want = 3 // services and Ease of Access apps
	}
	return k.SetDWordValue("SoftwareSASGeneration", want)
}
