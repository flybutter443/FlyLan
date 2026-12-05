//go:build !windows

package agent

import (
	"os"
	"path/filepath"
)

// Off Windows a drop point means FLYLAN_DROP_DIR (tests) or ~/Desktop.
func platformDropTarget(mode string, x, y float64, path string, virtual bool) (string, string, error) {
	if mode == "path" {
		d, err := cleanTargetDir(path)
		return d, "", err
	}
	d := os.Getenv("FLYLAN_DROP_DIR")
	if d == "" {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, "Desktop")
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", "", err
	}
	return d, "", nil
}
