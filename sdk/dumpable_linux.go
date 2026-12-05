package sdk

import "syscall"

// disableDumping clears the process's dumpable flag: other processes of the
// same user can then no longer read its /proc files (environ, mem) or ptrace
// it. The kernel and all workers run as one user.
func disableDumping() error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
