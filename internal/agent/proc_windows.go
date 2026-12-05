//go:build windows

package agent

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/flybutter443/FlyLan/internal/winproc"
)

// hideWindow keeps ffmpeg from flashing a console window.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

var (
	jobOnce sync.Once
	job     windows.Handle
)

// encoderJob is a job object that is killed when the agent exits, so a
// crashed or killed agent never leaves ffmpeg running.
func encoderJob() windows.Handle {
	jobOnce.Do(func() { job, _ = winproc.KillJob() })
	return job
}

// afterStart puts the encoder into encoderJob.
func afterStart(cmd *exec.Cmd) {
	j := encoderJob()
	if j == 0 || cmd.Process == nil {
		return
	}
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(ph)
	_ = windows.AssignProcessToJobObject(j, ph)
}

// restartSelf starts the updated agent outside the scheduled task's job,
// when the job allows it, so the task ending does not take it down.
func restartSelf(exe string) error {
	for _, flags := range []uint32{windows.CREATE_BREAKAWAY_FROM_JOB | windows.CREATE_NEW_PROCESS_GROUP, windows.CREATE_NEW_PROCESS_GROUP} {
		cmd := exec.Command(exe, restartArgs()...)
		cmd.Dir = filepath.Dir(exe)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		if err := cmd.Start(); err == nil {
			_ = cmd.Process.Release()
			return nil
		} else if flags&windows.CREATE_BREAKAWAY_FROM_JOB == 0 {
			return err
		}
	}
	return nil
}

// WaitForExit waits up to d for process pid to end.
func WaitForExit(pid int, d time.Duration) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return // already gone
	}
	defer windows.CloseHandle(h)
	_, _ = windows.WaitForSingleObject(h, uint32(d/time.Millisecond))
}

// ensurePeerFirewall lets other agents reach this one's LAN update port.
// Needs admin (the startup task runs elevated); installs from 0.4.1 add the
// rule themselves too.
func ensurePeerFirewall(port int, logf func(string, ...any)) {
	const name = "FlyLan Agent LAN"
	check := exec.Command("netsh", "advfirewall", "firewall", "show", "rule", "name="+name)
	hideWindow(check)
	if check.Run() == nil {
		return
	}
	exe, err := executable()
	if err != nil {
		return
	}
	add := exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name="+name, "dir=in", "action=allow",
		"program="+exe, "protocol=TCP", "localport="+strconv.Itoa(port), "profile=any")
	hideWindow(add)
	if out, err := add.CombinedOutput(); err != nil {
		logf("firewall rule for LAN updates not added (%v): %s", err, strings.TrimSpace(string(out)))
	}
}
