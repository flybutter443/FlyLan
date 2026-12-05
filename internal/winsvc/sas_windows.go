//go:build windows

package winsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var procSendSAS = windows.NewLazySystemDLL("sas.dll").NewProc("SendSAS")

// sasServer listens on a SYSTEM-only named pipe in Session 0 so the
// console-session child agent (-child, Session 1) can ask the real Windows
// service process to call SendSAS(FALSE). Windows silently ignores
// SendSAS(FALSE) from non-service child processes in Session 1.
type sasServer struct {
	name string
	logf func(string, ...any)
	sa   *windows.SecurityAttributes
	stop windows.Handle
	done chan struct{}
}

func startSASServer(ctx context.Context, logf func(string, ...any)) (*sasServer, error) {
	// Only LocalSystem (SY) may open this pipe.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)")
	if err != nil {
		return nil, fmt.Errorf("sas pipe security: %w", err)
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	stopEvt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("sas stop event: %w", err)
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	s := &sasServer{
		name: `\\.\pipe\FlyLanSAS-` + hex.EncodeToString(rnd[:]),
		logf: logf,
		sa:   sa,
		stop: stopEvt,
		done: make(chan struct{}),
	}
	go func() {
		<-ctx.Done()
		_ = windows.SetEvent(stopEvt)
	}()
	go s.loop(ctx)
	return s, nil
}

func (s *sasServer) close() {
	_ = windows.SetEvent(s.stop)
	<-s.done
	_ = windows.CloseHandle(s.stop)
}

func (s *sasServer) loop(ctx context.Context) {
	defer close(s.done)
	pipeName, err := windows.UTF16PtrFromString(s.name)
	if err != nil {
		s.logf("sas pipe name: %v", err)
		return
	}
	for ctx.Err() == nil {
		const openMode = windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED
		const pipeMode = windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT
		h, err := windows.CreateNamedPipe(pipeName, openMode, pipeMode, 4, 256, 256, 5000, s.sa)
		if err != nil {
			s.logf("sas CreateNamedPipe: %v", err)
			sleep(ctx, sessionEvery)
			continue
		}
		connected, keepGoing := s.waitConnect(ctx, h)
		if !keepGoing {
			_ = windows.CloseHandle(h)
			return
		}
		if !connected {
			_ = windows.CloseHandle(h)
			sleep(ctx, sessionEvery)
			continue
		}
		s.serveConn(ctx, h)
		_ = windows.DisconnectNamedPipe(h)
		_ = windows.CloseHandle(h)
	}
}

func (s *sasServer) waitConnect(ctx context.Context, h windows.Handle) (connected, keepGoing bool) {
	evt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(evt)
	ov := &windows.Overlapped{HEvent: evt}
	err = windows.ConnectNamedPipe(h, ov)
	if err == nil || errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return true, true
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		s.logf("sas ConnectNamedPipe: %v", err)
		return false, ctx.Err() == nil
	}
	handles := []windows.Handle{evt, s.stop}
	w, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
	if err != nil || w != windows.WAIT_OBJECT_0 {
		_ = windows.CancelIoEx(h, ov)
		return false, false
	}
	var dummy uint32
	if err := windows.GetOverlappedResult(h, ov, &dummy, true); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return false, ctx.Err() == nil
	}
	return true, true
}

func (s *sasServer) serveConn(ctx context.Context, h windows.Handle) {
	req, err := readOverlapped(h, s.stop, 64)
	if err != nil || ctx.Err() != nil {
		return
	}
	cmd := strings.TrimSpace(string(req))
	var reply string
	switch cmd {
	case "sas":
		if err := sendSASFromService(); err != nil {
			s.logf("sas: %v", err)
			reply = "err:" + err.Error() + "\n"
		} else {
			s.logf("sas: sent Ctrl+Alt+Del from service")
			reply = "ok\n"
		}
	default:
		reply = "err:unknown command\n"
	}
	_ = writeOverlapped(h, s.stop, []byte(reply))
	_ = windows.FlushFileBuffers(h)
}

func readOverlapped(h, stop windows.Handle, max int) ([]byte, error) {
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
		w, werr := windows.WaitForMultipleObjects([]windows.Handle{evt, stop}, false, 3000)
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

func writeOverlapped(h, stop windows.Handle, data []byte) error {
	evt, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(evt)
	ov := &windows.Overlapped{HEvent: evt}
	var n uint32
	err = windows.WriteFile(h, data, &n, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		w, werr := windows.WaitForMultipleObjects([]windows.Handle{evt, stop}, false, 3000)
		if werr != nil || w != windows.WAIT_OBJECT_0 {
			_ = windows.CancelIoEx(h, ov)
			return errors.New("timeout")
		}
		err = windows.GetOverlappedResult(h, ov, &n, true)
	}
	return err
}

func sendSASFromService() error {
	if err := allowSoftwareSAS(); err != nil {
		return fmt.Errorf("SoftwareSASGeneration policy: %w", err)
	}
	if err := procSendSAS.Find(); err != nil {
		return err
	}
	_, _, _ = procSendSAS.Call(0) // FALSE = caller is a Windows service (Session 0)
	return nil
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
