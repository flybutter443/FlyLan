package sdk

import (
	"errors"
	"net"
	"os"
)

// ListenWeb opens the plugin's web gateway socket (kernel >=0.8.6, manifest
// "contributes": {"web": true}). Serve plain HTTP on it; the center proxies
// /p/<plugin id>/... here with the prefix stripped, X-Forwarded-Prefix set,
// the client address in X-Real-IP and every cookie removed. Authenticate
// requests yourself (tokens in the URL or headers): the console session never
// reaches this server.
func ListenWeb() (net.Listener, error) {
	p := PluginEnv("WEB_SOCKET")
	if p == "" {
		return nil, errors.New("no web socket: declare \"web\": true in contributes (kernel >=0.8.6)")
	}
	_ = os.Remove(p)
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(p, 0o600)
	return ln, nil
}
