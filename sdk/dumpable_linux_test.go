package sdk

import (
	"syscall"
	"testing"
)

// The SDK's init has already run in this test binary.
func TestWorkerIsNotDumpable(t *testing.T) {
	v, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_GET_DUMPABLE, 0, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if v != 0 {
		t.Fatalf("PR_GET_DUMPABLE = %d, want 0", v)
	}
}
