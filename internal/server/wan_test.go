package server

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func TestWANSignalling(t *testing.T) {
	relay := &proto.Relay{STUN: proto.ICEServer{URLs: []string{"stun:1.2.3.4:47800"}}, Expires: 99}
	var who string
	dir, err := os.MkdirTemp("", "swtest")
	if err != nil {
		t.Fatal(err)
	}
	// The agent list is saved in the background: let it land first.
	t.Cleanup(func() { time.Sleep(200 * time.Millisecond); _ = os.RemoveAll(dir) })
	s := New(Config{DataDir: dir, AgentToken: "tok",
		Viewer:   func(t string) (bool, bool) { return t == "view", false },
		Relay:    func(w string) *proto.Relay { who = w; return relay },
		AgentICE: func() []proto.ICEServer { return []proto.ICEServer{{URLs: []string{"stun:1.2.3.4:47800"}}} },
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	agent, _, err := websocket.Dial(ctx, ws+"/ws/agent?token=tok", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.CloseNow()
	if err := wsjson.Write(ctx, agent, proto.Message{Type: proto.TypeHello, Hello: &proto.AgentInfo{ID: "pc1", Name: "PC1", Version: "0.7.0"}}); err != nil {
		t.Fatal(err)
	}
	viewer, _, err := websocket.Dial(ctx, ws+"/ws/viewer?t=view", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.CloseNow()
	var welcome proto.Message
	if err := wsjson.Read(ctx, viewer, &welcome); err != nil {
		t.Fatal(err)
	}
	if welcome.Type != proto.TypeWelcome || welcome.You != "127.0.0.1" || welcome.Relay == nil || welcome.Relay.Expires != 99 || who != "127.0.0.1" {
		t.Fatalf("welcome %+v (who %q)", welcome, who)
	}
	var list proto.Message
	for list.Type != proto.TypeAgents || len(list.Agents) == 0 || !list.Agents[0].Online {
		if err := wsjson.Read(ctx, viewer, &list); err != nil {
			t.Fatal(err)
		}
	}
	if list.Agents[0].Addr != "127.0.0.1" {
		t.Fatalf("agent addr %q", list.Agents[0].Addr)
	}

	for _, mode := range []string{"", "wan"} {
		if err := wsjson.Write(ctx, viewer, proto.Message{Type: proto.TypeOffer, Agent: "pc1", Session: "s-" + mode, SDP: "v=0", Mode: mode}); err != nil {
			t.Fatal(err)
		}
		var offer proto.Message
		for offer.Type != proto.TypeOffer {
			if err := wsjson.Read(ctx, agent, &offer); err != nil {
				t.Fatal(err)
			}
		}
		if mode == "" && (offer.Mode != "" || offer.ICE != nil) {
			t.Fatalf("LAN offer carries %+v", offer)
		}
		if mode == "wan" && (offer.Mode != "wan" || len(offer.ICE) != 1 || offer.ICE[0].URLs[0] != "stun:1.2.3.4:47800") {
			t.Fatalf("WAN offer %+v", offer)
		}
	}
}
