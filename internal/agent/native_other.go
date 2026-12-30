//go:build !windows

package agent

import "context"

type nativeHub struct{}

func probeNative(context.Context, func(string, ...any)) string { return "" }

func (a *Agent) closeNative() {}

func (s *Stream) encodeNative() (int, error) {
	return 0, errString("native capture is only available on Windows")
}
