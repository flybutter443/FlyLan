//go:build windows

// Package winsvc runs the agent as a Windows service (0.6.0): the service
// starts with Windows, before anyone logs in, and keeps one agent running
// as SYSTEM in the console session, so the wall sees and controls the login
// screen, the lock screen and UAC prompts too.
package winsvc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/flybutter443/FlyLan/internal/winproc"
)

const (
	// Name is the service name (sc query FlyLanAgent).
	Name = "FlyLanAgent"
	// TaskName is the logon fallback task name.
	TaskName = "FlyLanAgent"
	// exitUpdated is the agent's exit code after a self-update (agent.ExitUpdated).
	exitUpdated  = 3
	noSession    = 0xFFFFFFFF
	sessionEvery = 2 * time.Second
)

// IsService reports whether this process was started by the service manager.
func IsService() bool {
	ok, _ := svc.IsWindowsService()
	return ok
}

// Run serves the service until it is stopped.
func Run(logf func(string, ...any)) error {
	return svc.Run(Name, &handler{logf: logf})
}

type handler struct {
	logf func(string, ...any)
}

func (h *handler) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	if err := winproc.EnablePrivileges("SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"); err != nil {
		h.logf("privileges: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		h.logf("service: %v", err)
		return true, 1
	}
	job, err := winproc.KillJob()
	if err != nil {
		h.logf("service: job: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sasSrv, err := startSASServer(ctx, h.logf)
	if err != nil {
		h.logf("service: sas pipe: %v", err)
	}
	sup := &supervisor{exe: exe, job: job, logf: h.logf, updated: make(chan struct{}), done: make(chan struct{})}
	if sasSrv != nil {
		sup.sasPipe = sasSrv.name
		defer sasSrv.close()
	}
	if len(args) > 1 {
		sup.firstArgs = args[1:] // -wait-pid from the agent that installed us
	}
	go sup.loop(ctx)
	go removeTask()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	h.logf("service running (%s)", exe)
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-sup.done:
				case <-time.After(5 * time.Second):
				}
				h.logf("service stopped")
				return false, 0
			}
		case <-sup.updated:
			// The agent replaced the program files. Leave without saying
			// "stopped": the service manager's recovery action starts the
			// service again, now from the new program.
			h.logf("agent updated itself; restarting the service with the new program")
			if job != 0 {
				_ = windows.TerminateJobObject(job, 1)
			}
			os.Exit(1)
		}
	}
}

// supervisor keeps one agent running in the console session.
type supervisor struct {
	exe       string
	job       windows.Handle
	sasPipe   string
	logf      func(string, ...any)
	firstArgs []string
	updated   chan struct{}
	done      chan struct{}
}

func (s *supervisor) loop(ctx context.Context) {
	defer close(s.done)
	backoff := time.Second
	for ctx.Err() == nil {
		sess := windows.WTSGetActiveConsoleSessionId()
		if sess == noSession {
			sleep(ctx, sessionEvery) // switching sessions
			continue
		}
		args := []string{"-child"}
		if s.sasPipe != "" {
			args = append(args, "-sas-pipe="+s.sasPipe)
		}
		args = append(args, s.firstArgs...)
		s.firstArgs = nil
		p, err := s.start(sess, args)
		if err != nil {
			s.logf("start agent in session %d: %v", sess, err)
			sleep(ctx, backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		s.logf("agent started in session %d (pid %d)", sess, p.Pid)
		started := time.Now()
		exited := make(chan uint32, 1)
		go func() {
			code, err := p.Wait()
			if err != nil {
				code = 1
			}
			exited <- code
		}()
		tick := time.NewTicker(sessionEvery)
	watch:
		for {
			select {
			case code := <-exited:
				p.Close()
				s.cleanup()
				if code == exitUpdated {
					close(s.updated)
					tick.Stop()
					return
				}
				s.logf("agent exited with code %d", code)
				if time.Since(started) > time.Minute {
					backoff = time.Second
				}
				sleep(ctx, backoff)
				backoff = min(backoff*2, 30*time.Second)
				break watch
			case <-tick.C:
				if now := windows.WTSGetActiveConsoleSessionId(); now != sess && now != noSession {
					s.logf("console session %d -> %d, moving the agent", sess, now)
					s.stop(p, exited)
					backoff = time.Second
					break watch
				}
			case <-ctx.Done():
				s.stop(p, exited)
				tick.Stop()
				return
			}
		}
		tick.Stop()
	}
}

func (s *supervisor) start(sess uint32, args []string) (*winproc.Proc, error) {
	tok, err := winproc.SessionToken(sess)
	if err != nil {
		return nil, err
	}
	defer tok.Close()
	return winproc.Start(winproc.Options{Token: tok, Exe: s.exe, Args: args, Dir: filepath.Dir(s.exe),
		Desktop: `winsta0\default`, Job: s.job})
}

func (s *supervisor) stop(p *winproc.Proc, exited <-chan uint32) {
	p.Kill()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
	}
	p.Close()
	s.cleanup()
}

// cleanup ends what the agent left (ffmpeg, a drop helper): the job holds
// only the agent and its children.
func (s *supervisor) cleanup() {
	if s.job != 0 {
		_ = windows.TerminateJobObject(s.job, 1)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func hidden(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

// removeTask deletes the logon task older versions ran from.
func removeTask() {
	_ = hidden("schtasks", "/Delete", "/TN", TaskName, "/F").Run()
}

// state reports whether the service exists and runs, with the least rights
// (works for normal users too).
func state() (installed, running bool) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, false
	}
	defer windows.CloseServiceHandle(m)
	n, _ := windows.UTF16PtrFromString(Name)
	h, err := windows.OpenService(m, n, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, false
	}
	defer windows.CloseServiceHandle(h)
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(h, &st); err != nil {
		return true, false
	}
	return true, st.CurrentState == windows.SERVICE_RUNNING || st.CurrentState == windows.SERVICE_START_PENDING
}

// Install creates (or updates) the service for this program, starts it
// with startArgs when it is not running, and locks the program folder:
// the service runs it as SYSTEM, so normal users must not be able to
// replace it.
func Install(startArgs []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("需要管理员权限: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err == nil {
		c, err := s.Config()
		if err == nil {
			c.BinaryPathName = windows.EscapeArg(exe) + " -service"
			c.StartType = mgr.StartAutomatic
			c.ServiceStartName = ""
			err = s.UpdateConfig(c)
		}
		if err != nil {
			s.Close()
			return fmt.Errorf("update service: %w", err)
		}
	} else {
		s, err = m.CreateService(Name, exe, mgr.Config{
			DisplayName: "FlyLan Agent",
			Description: "FlyLan 局域网远控被控端：开机即在线，支持锁屏、登录界面与 UAC 弹窗的实时监看与远程控制。",
			StartType:   mgr.StartAutomatic,
		}, "-service")
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
	}
	defer s.Close()
	// Restart after a crash and after the update exit (2 s, 5 s, then
	// every 10 s); the counter resets after a day.
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 2 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
	}, 86400); err != nil {
		return fmt.Errorf("recovery: %w", err)
	}
	_ = s.SetRecoveryActionsOnNonCrashFailures(true)
	lockDir(filepath.Dir(exe))
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Running || st.State == svc.StartPending {
		return nil
	}
	if err := s.Start(startArgs...); err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	return nil
}

// lockDir gives the program folder to SYSTEM and Administrators; users
// keep read and run (the drop helper runs as the user). Before 0.6.0 users
// could change it, and files an agent running as the user wrote are owned
// by that user, so owners are reset too.
func lockDir(dir string) {
	_ = hidden("icacls", dir, "/setowner", "*S-1-5-32-544", "/T", "/C", "/Q").Run()
	_ = hidden("icacls", dir, "/inheritance:r", "/grant:r",
		"*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F", "*S-1-5-32-545:(OI)(CI)RX", "/C", "/Q").Run()
	_ = hidden("icacls", filepath.Join(dir, "*"), "/reset", "/T", "/C", "/Q").Run()
}

// Uninstall stops and removes the service.
func Uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("需要管理员权限: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	if st, err := s.Control(svc.Stop); err == nil {
		for end := time.Now().Add(15 * time.Second); st.State != svc.Stopped && time.Now().Before(end); {
			time.Sleep(300 * time.Millisecond)
			if st, err = s.Query(); err != nil {
				break
			}
		}
	}
	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return err
	}
	return nil
}

// TakeOver is called by an agent started the old way (the logon task, or by
// hand). It returns true when the service runs the agent instead, and this
// process should exit:
//   - the service is running already;
//   - or this process is elevated and installed and started it.
//
// Without admin rights it returns false and the agent runs here as before.
func TakeOver(logf func(string, ...any)) bool {
	installed, running := state()
	elevated := windows.GetCurrentProcessToken().IsElevated()
	if running {
		logf("the FlyLan service runs the agent; this copy exits")
		if elevated {
			removeTask()
		}
		return true
	}
	if !elevated {
		if installed {
			logf("the FlyLan service is installed but stopped, and this copy has no admin rights to start it; running here")
		} else {
			logf("no admin rights to install the FlyLan service; running here (the login and lock screens stay out of reach)")
		}
		return false
	}
	if err := Install([]string{"-wait-pid=" + strconv.Itoa(os.Getpid())}); err != nil {
		logf("could not install the FlyLan service (%v); running here", err)
		return false
	}
	removeTask()
	logf("installed the FlyLan service; it runs the agent from now on")
	return true
}
