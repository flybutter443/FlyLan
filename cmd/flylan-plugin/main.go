// Command flylan-plugin is the FlyButter worker of FlyLan. It runs the
// same signalling hub and view/control page as flylan-server, behind the
// center's plugin web gateway (/p/fly.lan/), and hands out access links
// and the agent installer through console page actions.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/flybutter443/FlyLan/internal/server"
	"github.com/flybutter443/FlyLan/sdk"
)

const (
	pluginID      = "fly.lan"
	pluginVersion = "1.2.2-pre.5"
	prefix        = "/p/" + pluginID
)

func main() {
	socket := flag.String("socket", os.Getenv("RADAR_PLUGIN_SOCKET"), "")
	id := flag.String("id", pluginID, "")
	version := flag.String("version", pluginVersion, "")
	flag.Parse()
	dir := strings.TrimSpace(sdk.PluginEnv("DATA_DIR"))
	if dir == "" {
		log.Fatal("FLYBUTTER_PLUGIN_DATA_DIR is required")
	}
	w, err := newWorker(dir)
	if err != nil {
		log.Fatal(err)
	}
	ln, err := sdk.ListenWeb()
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		srv := &http.Server{Handler: w.hub.Handler(), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(srv.Serve(ln))
	}()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go w.alerts.run(ctx)
	if err := sdk.NewServer(*id, *version, w).Serve(ctx, *socket); err != nil {
		log.Fatal(err)
	}
}

type worker struct {
	dir     string
	tickets *tickets
	secrets *secrets
	hub     *server.Server
	relay   *relayManager
	alerts  *alerter
}

func newWorker(dir string) (*worker, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	w := &worker{dir: dir, tickets: loadTickets(dir), secrets: loadSecrets(dir)}
	if w.secrets.AgentToken == "" || w.secrets.RelaySecret == "" {
		return nil, errors.New("could not create the agent token")
	}
	w.relay = newRelayManager(dir, w.secrets.RelaySecret)
	w.relay.start()
	w.hub = server.New(server.Config{
		DataDir:    dir,
		AgentToken: w.secrets.AgentToken,
		Viewer: func(t string) (bool, bool) {
			if w.tickets.use(t, scopeControl) {
				return true, true
			}
			return w.tickets.use(t, scopeView), false
		},
		AgentVersion: pluginVersion,
		Routes: map[string]http.HandlerFunc{"/download": w.downloadPage, "/agent.zip": w.agentKit,
			"/update/": w.updateFile},
		Relay:     w.relay.viewer,
		AgentICE:  w.relay.agentICE,
		StateAuth: func(t string) bool { return server.Equal(t, w.secrets.stateToken()) },
		Logf:      log.Printf,
	})
	w.alerts = newAlerter(dir, w.hub.Agents)
	return w, nil
}

func (w *worker) Invoke(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Origin  string          `json:"origin"`
		ID      string          `json:"id"`
		Name    string          `json:"name"`
		Host    *string         `json:"host"`
		CapKbps *int            `json:"capKbps"`
		Alerts  *alertSettings  `json:"alerts"`
		AgentID string          `json:"agentId"`
		Action  string          `json:"action"`
		Params  json.RawMessage `json:"params"`
	}
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &in)
	}
	switch method {
	case "agent.list":
		return marshal(map[string]any{"agents": w.hub.Agents(), "controlling": w.hub.ControllingAgents()})
	case "agent.exec":
		aid := strings.TrimSpace(in.AgentID)
		if aid == "" {
			aid = strings.TrimSpace(in.ID)
		}
		if aid == "" || strings.TrimSpace(in.Action) == "" {
			return nil, errors.New("agentId and action are required")
		}
		return w.hub.ExecAgent(ctx, aid, strings.TrimSpace(in.Action), in.Params)
	case "wall.state":
		agents := w.hub.Agents()
		online := 0
		for _, a := range agents {
			if a.Online {
				online++
			}
		}
		return marshal(map[string]any{"agents": agents, "online": online, "total": len(agents), "viewers": w.hub.Viewers(), "prefix": prefix,
			"agentVersion": pluginVersion, "signed": bundleSigned(), "relay": w.relay.state(), "alerts": w.alerts.state()})
	case "wall.alerts":
		if in.Alerts == nil {
			return nil, errors.New("没有设置")
		}
		if err := w.alerts.update(ctx, *in.Alerts); err != nil {
			return nil, err
		}
		return marshal(w.alerts.state())
	case "wall.relay":
		if err := w.relay.update(in.Host, in.CapKbps); err != nil {
			return nil, err
		}
		return marshal(w.relay.state())
	case "wall.open":
		t, err := w.tickets.issue(scopeView, cleanOrigin(in.Origin))
		if err != nil {
			return nil, err
		}
		return marshal(map[string]any{"path": prefix + "/?t=" + t})
	case "wall.control":
		t, err := w.tickets.issue(scopeControl, cleanOrigin(in.Origin))
		if err != nil {
			return nil, err
		}
		return marshal(map[string]any{"path": prefix + "/?t=" + t})
	case "wall.agent":
		origin := cleanOrigin(in.Origin)
		t, err := w.tickets.issue(scopeAgent, origin)
		if err != nil {
			return nil, err
		}
		// The console opens the download page, not the zip: Chrome drops a
		// download whose initiator is the sandboxed plugin frame (no
		// allow-downloads there), even in a new tab. The page starts it.
		out := map[string]any{"download": prefix + "/download?t=" + t, "token": w.secrets.AgentToken, "prefix": prefix}
		if origin != "" {
			out["server"] = origin + prefix
		}
		return marshal(out)
	case "wall.rename":
		name := strings.TrimSpace(in.Name)
		if len([]rune(name)) > 40 {
			return nil, errors.New("名字最多 40 个字")
		}
		if !w.hub.Rename(in.ID, name) {
			return nil, errors.New("没有这台电脑")
		}
		return marshal(map[string]any{"ok": true})
	case "wall.forget":
		if !w.hub.Forget(in.ID) {
			return nil, errors.New("在线的电脑不能移除")
		}
		return marshal(map[string]any{"ok": true})
	case "wall.revokeControl":
		n := w.tickets.revoke(scopeControl)
		w.hub.DropViewers()
		return marshal(map[string]any{"revoked": n})
	case "wall.revoke":
		n := w.tickets.revoke(scopeView, scopeControl)
		w.hub.DropViewers()
		return marshal(map[string]any{"revoked": n})
	case "wall.stateApi":
		origin := cleanOrigin(in.Origin)
		out := map[string]any{"token": w.secrets.stateToken(), "prefix": prefix}
		if origin != "" {
			out["server"] = origin + prefix
		}
		return marshal(out)
	case "wall.resetStateToken":
		tok, err := w.secrets.resetStateToken()
		if err != nil {
			return nil, err
		}
		origin := cleanOrigin(in.Origin)
		out := map[string]any{"token": tok, "prefix": prefix}
		if origin != "" {
			out["server"] = origin + prefix
		}
		return marshal(out)
	}
	return nil, errors.New("unknown method " + method)
}

func marshal(v any) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	return b, err
}

// cleanOrigin keeps only scheme://host[:port] of the console address the
// page reports, so nothing else ends up in installer files.
func cleanOrigin(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return ""
	}
	scheme, rest, _ := strings.Cut(s, "://")
	host, _, _ := strings.Cut(rest, "/")
	if host == "" || strings.ContainsAny(host, " \"'<>\\@") {
		return ""
	}
	return scheme + "://" + host
}
