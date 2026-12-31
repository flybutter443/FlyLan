package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func TestExecAgentRoundTrip(t *testing.T) {
	dir, err := os.MkdirTemp("", "flylan-exec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { time.Sleep(250 * time.Millisecond); _ = os.RemoveAll(dir) })

	srv := New(Config{DataDir: dir, AgentToken: "tok"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/agent?token=tok"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial agent: %v", err)
	}
	defer c.CloseNow()

	if err := wsjson.Write(ctx, c, proto.Message{
		Type:  proto.TypeHello,
		Hello: &proto.AgentInfo{ID: "pc-1", Name: "一号机", OS: "windows", Control: true},
	}); err != nil {
		t.Fatalf("hello: %v", err)
	}

	// Wait until server registers agent
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.Agents()) == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	// Mock agent replies to TypeExec
	go func() {
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				return
			}
			if m.Type == proto.TypeExec && m.ExecReq != nil {
				_ = wsjson.Write(ctx, c, proto.Message{
					Type:     proto.TypeExec,
					Session:  m.Session,
					ExecResp: &proto.ExecResp{Data: json.RawMessage(`{"ok":true,"echo":"` + m.ExecReq.Action + `"}`)},
				})
			}
		}
	}()

	raw, err := srv.ExecAgent(ctx, "pc-1", "ping", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("ExecAgent: %v", err)
	}
	if !strings.Contains(string(raw), `"echo":"ping"`) {
		t.Fatalf("unexpected reply: %s", string(raw))
	}

	// Offline agent returns error cleanly
	if _, err := srv.ExecAgent(ctx, "missing-pc", "ping", nil); err == nil {
		t.Fatal("expected error for offline agent")
	}
}
