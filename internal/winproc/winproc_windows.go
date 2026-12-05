//go:build windows

// Package winproc starts Windows processes the way os/exec cannot: on a
// given desktop (winsta0\Winlogon for the lock screen and UAC), with
// another user's token, or into a job before they run.
package winproc

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Options for Start. Std handles are the child's ends; Start passes
// inheritable copies to the child and nothing else, so concurrent starts
// never leak pipe ends into each other.
type Options struct {
	Token   windows.Token // 0: same user as this process
	Exe     string
	Args    []string // after argv[0]
	Dir     string
	Desktop string  // e.g. `winsta0\default`; empty inherits
	Env     *uint16 // environment block; nil inherits
	Stdin   windows.Handle
	Stdout  windows.Handle
	Stderr  windows.Handle
	Job     windows.Handle // assigned before the first instruction runs
	Visible bool           // show normal GUI window (do not hide or set CREATE_NO_WINDOW)
}

// Proc is a started process.
type Proc struct {
	Handle windows.Handle
	Pid    uint32
	once   sync.Once
}

// Start starts a hidden process.
func Start(o Options) (*Proc, error) {
	exe, err := windows.UTF16PtrFromString(o.Exe)
	if err != nil {
		return nil, err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{o.Exe}, o.Args...)))
	if err != nil {
		return nil, err
	}
	var dir *uint16
	if o.Dir != "" {
		if dir, err = windows.UTF16PtrFromString(o.Dir); err != nil {
			return nil, err
		}
	}
	si := new(windows.StartupInfoEx)
	si.Cb = uint32(unsafe.Sizeof(si.StartupInfo))
	si.Flags = windows.STARTF_USESHOWWINDOW
	if o.Visible {
		si.ShowWindow = windows.SW_SHOWNORMAL
	} else {
		si.ShowWindow = windows.SW_HIDE
	}
	if o.Desktop != "" {
		if si.Desktop, err = windows.UTF16PtrFromString(o.Desktop); err != nil {
			return nil, err
		}
	}
	var flags uint32
	if !o.Visible {
		flags = windows.CREATE_NO_WINDOW
	}
	if o.Env != nil {
		flags |= windows.CREATE_UNICODE_ENVIRONMENT
	}
	if o.Job != 0 {
		flags |= windows.CREATE_SUSPENDED
	}

	syscall.ForkLock.Lock()
	// Inheritable copies, made under ForkLock so os/exec starts in other
	// goroutines cannot pick them up meanwhile.
	var std [3]windows.Handle
	var list []windows.Handle
	copies := map[windows.Handle]windows.Handle{}
	for i, h := range []windows.Handle{o.Stdin, o.Stdout, o.Stderr} {
		if h == 0 || err != nil {
			continue
		}
		if d, ok := copies[h]; ok {
			std[i] = d
			continue
		}
		p := windows.CurrentProcess()
		var d windows.Handle
		if err = windows.DuplicateHandle(p, h, p, &d, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			break
		}
		copies[h], std[i] = d, d
		list = append(list, d)
	}
	var attrs *windows.ProcThreadAttributeListContainer
	if err == nil && len(list) > 0 {
		attrs, err = windows.NewProcThreadAttributeList(1)
		if err == nil {
			err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&list[0]), uintptr(len(list))*unsafe.Sizeof(list[0]))
		}
		if err == nil {
			si.Cb = uint32(unsafe.Sizeof(*si))
			si.ProcThreadAttributeList = attrs.List()
			si.Flags |= windows.STARTF_USESTDHANDLES
			si.StdInput, si.StdOutput, si.StdErr = std[0], std[1], std[2]
			flags |= windows.EXTENDED_STARTUPINFO_PRESENT
		}
	}
	var pi windows.ProcessInformation
	if err == nil {
		if o.Token != 0 {
			err = windows.CreateProcessAsUser(o.Token, exe, cmdline, nil, nil, len(list) > 0, flags, o.Env, dir, &si.StartupInfo, &pi)
		} else {
			err = windows.CreateProcess(exe, cmdline, nil, nil, len(list) > 0, flags, o.Env, dir, &si.StartupInfo, &pi)
		}
	}
	for _, h := range list {
		_ = windows.CloseHandle(h)
	}
	syscall.ForkLock.Unlock()
	if attrs != nil {
		attrs.Delete()
	}
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", o.Exe, err)
	}
	if o.Job != 0 {
		_ = windows.AssignProcessToJobObject(o.Job, pi.Process)
		_, _ = windows.ResumeThread(pi.Thread)
	}
	_ = windows.CloseHandle(pi.Thread)
	return &Proc{Handle: pi.Process, Pid: pi.ProcessId}, nil
}

// Wait waits for the process to end and returns its exit code.
func (p *Proc) Wait() (uint32, error) {
	if _, err := windows.WaitForSingleObject(p.Handle, windows.INFINITE); err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(p.Handle, &code); err != nil {
		return 0, err
	}
	return code, nil
}

// Kill ends the process.
func (p *Proc) Kill() { _ = windows.TerminateProcess(p.Handle, 1) }

// Close releases the handle; call after Wait.
func (p *Proc) Close() { p.once.Do(func() { _ = windows.CloseHandle(p.Handle) }) }

// Pipe makes an anonymous pipe whose ends are not inheritable.
func Pipe() (r, w windows.Handle, err error) {
	err = windows.CreatePipe(&r, &w, nil, 0)
	return
}

// Null opens NUL for a child's stdin.
func Null() (windows.Handle, error) {
	p, _ := windows.UTF16PtrFromString("NUL")
	return windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
}

// KillJob returns a job object whose processes die when it is closed (or
// this process exits).
func KillJob() (windows.Handle, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

// EnablePrivileges turns on privileges this process holds but has off.
// LocalSystem holds them all; errors for missing ones are joined.
func EnablePrivileges(names ...string) error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	var errs []error
	for _, n := range names {
		var luid windows.LUID
		p, _ := windows.UTF16PtrFromString(n)
		if err := windows.LookupPrivilegeValue(nil, p, &luid); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// SessionToken is this process's token moved into session: the same
// account (SYSTEM), running in the console session the user sees.
func SessionToken(session uint32) (windows.Token, error) {
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ADJUST_SESSIONID, &self); err != nil {
		return 0, err
	}
	defer self.Close()
	var tok windows.Token
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &tok); err != nil {
		return 0, err
	}
	if err := windows.SetTokenInformation(tok, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4); err != nil {
		tok.Close()
		return 0, fmt.Errorf("set session %d: %w", session, err)
	}
	return tok, nil
}

// OwnSession is the session this process runs in.
func OwnSession() uint32 {
	var s uint32
	_ = windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &s)
	return s
}
