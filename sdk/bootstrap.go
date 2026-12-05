package sdk

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
)

// BootstrapFDEnv names the inherited pipe through which the kernel hands a
// runtime 2 worker its secrets (manifest "runtime": 2). Unlike the
// environment, the pipe cannot be read through /proc/<pid>/environ by the
// other processes of the user while the worker starts.
//
// The pipe carries one JSON object of strings. SECRET stays inside the SDK;
// every other entry (DATABASE_URL, POSTGRES_DSN) is exported with os.Setenv,
// which changes the process's own view of the environment, not /proc.
const BootstrapFDEnv = "FLYBUTTER_PLUGIN_BOOTSTRAP_FD"

var bootstrapSecret string
var bootstrapErr error

func init() {
	// First, before the worker's own code runs: from here on processes of the
	// same user cannot read this one's /proc files or attach to it.
	_ = disableDumping()
	bootstrapSecret, bootstrapErr = loadBootstrap()
}

func loadBootstrap() (string, error) {
	raw, ok := os.LookupEnv(BootstrapFDEnv)
	if !ok {
		return "", nil
	}
	_ = os.Unsetenv(BootstrapFDEnv)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return "", fmt.Errorf("invalid %s %q", BootstrapFDEnv, raw)
	}
	f := os.NewFile(uintptr(fd), "flybutter-bootstrap")
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return "", fmt.Errorf("read plugin bootstrap: %w", err)
	}
	var vals map[string]string
	if err := json.Unmarshal(data, &vals); err != nil {
		return "", fmt.Errorf("decode plugin bootstrap: %w", err)
	}
	secret := vals["SECRET"]
	delete(vals, "SECRET")
	for k, v := range vals {
		if err := os.Setenv(k, v); err != nil {
			return "", err
		}
	}
	return secret, nil
}
