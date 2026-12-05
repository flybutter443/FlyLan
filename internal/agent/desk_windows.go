//go:build windows

package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/flybutter443/FlyLan/internal/winproc"
)

// Under the Windows service (0.6.0) the agent runs as SYSTEM in the
// console session, so it is there before anyone logs in. The screen then
// moves between desktops: Default (the user's), Winlogon (login, lock
// screen, UAC prompts) and Screen-saver. A program only sees and controls
// the desktop its thread is on, so:
//
//   - ffmpeg is started on the input desktop, and again whenever it changes
//     (deskGen);
//   - SendInput and the pointer reads run on one OS thread that follows the
//     input desktop (onDesk).

var (
	procOpenInputDesktop         = user32.NewProc("OpenInputDesktop")
	procGetUserObjectInformation = user32.NewProc("GetUserObjectInformationW")
	procSetThreadDesktop         = user32.NewProc("SetThreadDesktop")
	procCloseDesktop             = user32.NewProc("CloseDesktop")
)

const (
	uoiName           = 2
	desktopReadObject = 0x0001
	genericAll        = 0x10000000
	desktopAllAccess  = 0x01FF
)

// ExitUpdated is the agent's exit code after it updated itself under the
// service: the service then restarts so both run the new program.
const ExitUpdated = 3

var (
	serviceChild bool
	sasPipeName  string
	desk         *deskWorker
)

func openInputDesktop(access uint32) uintptr {
	h, _, _ := procOpenInputDesktop.Call(0, 0, uintptr(access))
	return h
}

func openInputDesktopForInput() (uintptr, error) {
	if h, _, _ := procOpenInputDesktop.Call(0, 0, uintptr(genericAll)); h != 0 {
		return h, nil
	}
	h, _, err := procOpenInputDesktop.Call(0, 0, uintptr(desktopAllAccess))
	if h != 0 {
		return h, nil
	}
	return 0, err
}

func desktopName(h uintptr) string {
	buf := make([]uint16, 128)
	var n uint32
	r, _, _ := procGetUserObjectInformation.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// inputDesktop is the name of the desktop that gets keyboard and mouse now
// ("" when it cannot be opened, as for a normal user on the lock screen).
func inputDesktop() string {
	h := openInputDesktop(desktopReadObject)
	if h == 0 {
		return ""
	}
	defer procCloseDesktop.Call(h)
	return desktopName(h)
}

// EnableServiceChild switches this process to running under the service:
// follow the input desktop, route Ctrl+Alt+Del through the Session 0
// service pipe, and leave restarts after an update to the service.
func EnableServiceChild(logf func(string, ...any), sasPipe string) {
	serviceChild = true
	sasPipeName = sasPipe
	if err := winproc.EnablePrivileges("SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"); err != nil {
		logf("privileges: %v", err)
	}
	desk = &deskWorker{calls: make(chan func()), logf: logf}
	go desk.loop()
	go watchDesktop(logf)
	restartFn = func(string) error { return nil }
	exitProcess = func(int) { os.Exit(ExitUpdated) }
}

func watchDesktop(logf func(string, ...any)) {
	cur := inputDesktop()
	logf("input desktop: %s", cur)
	for {
		time.Sleep(250 * time.Millisecond)
		n := inputDesktop()
		if n == "" || n == cur {
			continue
		}
		logf("input desktop: %s -> %s", cur, n)
		cur = n
		deskGen.Add(1)
	}
}

// deskWorker runs calls on one locked OS thread attached to the input
// desktop. The thread owns no windows, so SetThreadDesktop works on it.
// If SetThreadDesktop ever fails with ERROR_BUSY (the thread acquired state
// on its old desktop), we recycle to a brand-new OS thread so input never
// stays permanently stuck on the wrong desktop.
type deskWorker struct {
	calls       chan func()
	logf        func(string, ...any)
	lastRecycle time.Time
}

func (w *deskWorker) loop() {
	runtime.LockOSThread()
	var cur uintptr
	var name string
	var checked time.Time
	var lastGen uint64
	var lastErrLog time.Time
	logErr := func(format string, args ...any) {
		if w.logf != nil && time.Since(lastErrLog) > 5*time.Second {
			lastErrLog = time.Now()
			w.logf(format, args...)
		}
	}
	for f := range w.calls {
		gen := deskGen.Load()
		if cur == 0 || gen != lastGen || time.Since(checked) > 200*time.Millisecond {
			checked = time.Now()
			lastGen = gen
			h, err := openInputDesktopForInput()
			if h == 0 {
				logErr("OpenInputDesktop failed: %v", err)
			} else {
				n := desktopName(h)
				if n != name || cur == 0 {
					if r, _, serr := procSetThreadDesktop.Call(h); r != 0 {
						if cur != 0 {
							procCloseDesktop.Call(cur)
						}
						cur, name = h, n
					} else {
						procCloseDesktop.Call(h)
						logErr("SetThreadDesktop(%s) failed: %v", n, serr)
						// ERROR_BUSY means this OS thread cannot switch desktops;
						// hand off to a fresh OS thread and exit this one without
						// UnlockOSThread so the Go runtime terminates it cleanly.
						if serr == windows.ERROR_BUSY && time.Since(w.lastRecycle) > 2*time.Second {
							w.lastRecycle = time.Now()
							if cur != 0 {
								procCloseDesktop.Call(cur)
							}
							go w.loop()
							go func(fn func()) { w.calls <- fn }(f)
							return
						}
					}
				} else {
					procCloseDesktop.Call(h)
				}
			}
		}
		f()
	}
	if cur != 0 {
		procCloseDesktop.Call(cur)
	}
}

// onDesk runs f on the input desktop (directly when not under the service).
func onDesk(f func()) {
	if desk == nil {
		f()
		return
	}
	done := make(chan struct{})
	desk.calls <- func() {
		defer close(done)
		f()
	}
	<-done
}

// startFFmpeg starts ffmpeg; under the service on the input desktop.
func startFFmpeg(ctx context.Context, ffmpeg string, args []string, stderr io.Writer) (io.ReadCloser, func() error, error) {
	if !serviceChild {
		return startFFmpegExec(ctx, ffmpeg, args, stderr)
	}
	name := inputDesktop()
	if name == "" {
		name = "Default"
	}
	outR, outW, err := winproc.Pipe()
	if err != nil {
		return nil, nil, err
	}
	errR, errW, err := winproc.Pipe()
	if err != nil {
		windows.CloseHandle(outR)
		windows.CloseHandle(outW)
		return nil, nil, err
	}
	nul, _ := winproc.Null()
	p, err := winproc.Start(winproc.Options{Exe: ffmpeg, Args: args, Desktop: `winsta0\` + name,
		Stdin: nul, Stdout: outW, Stderr: errW, Job: encoderJob()})
	windows.CloseHandle(outW)
	windows.CloseHandle(errW)
	if nul != 0 {
		windows.CloseHandle(nul)
	}
	if err != nil {
		windows.CloseHandle(outR)
		windows.CloseHandle(errR)
		return nil, nil, err
	}
	out := os.NewFile(uintptr(outR), "ffmpeg-stdout")
	ef := os.NewFile(uintptr(errR), "ffmpeg-stderr")
	errDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(stderr, ef)
		_ = ef.Close()
		close(errDone)
	}()
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			p.Kill()
		case <-stop:
		}
	}()
	wait := func() error {
		code, err := p.Wait()
		close(stop)
		<-errDone
		_ = out.Close()
		p.Close()
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("exit status %d", code)
		}
		return nil
	}
	return out, wait, nil
}
