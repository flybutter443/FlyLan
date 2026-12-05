//go:build !windows

package agent

import (
	"context"
	"io"
)

func startFFmpeg(ctx context.Context, ffmpeg string, args []string, stderr io.Writer) (io.ReadCloser, func() error, error) {
	return startFFmpegExec(ctx, ffmpeg, args, stderr)
}

// onDesk runs f; only the Windows service moves it to the input desktop.
func onDesk(f func()) { f() }

func inputDesktop() string { return "" }

// EnableServiceChild is Windows only.
func EnableServiceChild(logf func(string, ...any), sasPipe string) {}

// DropHelper is Windows only.
func DropHelper(spec string) int { return 2 }

// LockHelper is Windows only.
func LockHelper() error { return nil }
