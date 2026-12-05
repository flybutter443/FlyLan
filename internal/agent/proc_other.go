//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// hideWindow also makes the encoder die with the agent on Linux.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}

func afterStart(cmd *exec.Cmd) {}

// restartSelf starts the updated agent in its own session.
func restartSelf(exe string) error {
	cmd := exec.Command(exe, restartArgs()...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// WaitForExit waits up to d for process pid to end.
func WaitForExit(pid int, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func ensurePeerFirewall(port int, logf func(string, ...any)) {}
