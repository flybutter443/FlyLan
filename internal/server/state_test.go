package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func TestStateAPIAndBroadcast(t *testing.T) {
	dir, err := os.MkdirTemp("", "swst")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { time.Sleep(200 * time.Millisecond); _ = os.RemoveAll(dir) })

	s := New(Config{
		DataDir:    dir,
		AgentToken: "agtok",
		Viewer:     func(tok string) (bool, bool) { return tok == "view", false },
		StateAuth:  func(tok string) bool { return Equal(tok, "sttok") },
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	// Auth required on all /api/state/* routes.
	res, err := http.Get(srv.URL + "/api/state/agents")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", res.StatusCode)
	}

	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect an agent that replies to snap requests.
	agent, _, err := websocket.Dial(ctx, ws+"/ws/agent?token=agtok", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.CloseNow()
	_ = wsjson.Write(ctx, agent, proto.Message{Type: proto.TypeHello, Hello: &proto.AgentInfo{ID: "pc1", Name: "PC-1", Version: "0.14.0"}})

	fakeJPEG := []byte{0xff, 0xd8, 0xff, 0xd9}
	go func() {
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, agent, &m); err != nil {
				return
			}
			if m.Type == proto.TypeSnap {
				_ = wsjson.Write(ctx, agent, proto.Message{
					Type:    proto.TypeSnap,
					Session: m.Session,
					Snap: &proto.Snap{
						Width:   640,
						Height:  360,
						JPEG:    base64.StdEncoding.EncodeToString(fakeJPEG),
						Desktop: "Default",
						Window:  "测试窗口",
					},
				})
			}
		}
	}()

	// Connect a viewer to observe state broadcasts.
	viewer, _, err := websocket.Dial(ctx, ws+"/ws/viewer?t=view", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.CloseNow()
	readAgents := func() []proto.AgentView {
		t.Helper()
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, viewer, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type == proto.TypeAgents {
				return m.Agents
			}
		}
	}
	// Drain initial welcome + agents list.
	readAgents()

	// 1. Snapshot endpoint returns JPEG bytes and metadata headers.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state/snap?agent=pc1&w=640&q=70", nil)
	req.Header.Set("Authorization", "Bearer sttok")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("snap status = %d, body = %s", res.StatusCode, string(body))
	}
	if !bytes.Equal(body, fakeJPEG) {
		t.Fatalf("snap body mismatch: got %x", body)
	}
	if got := res.Header.Get("X-ScreenWall-Desktop"); got != "Default" {
		t.Fatalf("desktop header = %q", got)
	}
	win, _ := url.QueryUnescape(res.Header.Get("X-ScreenWall-Window"))
	if win != "测试窗口" {
		t.Fatalf("window header = %q", win)
	}

	// 2. Report state -> viewer receives broadcast with State set.
	postState := func(payload string) map[string]any {
		t.Helper()
		r, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/state/report?token=sttok", strings.NewReader(payload))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("report status = %d: %s", resp.StatusCode, b)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	out := postState(`{"agent":"pc1","state":{"label":"游戏中","tone":"good","detail":"检测到主界面","rule":"r1","confidence":0.92}}`)
	if out["changed"] != true {
		t.Fatalf("expected changed=true, got %+v", out)
	}
	agents := readAgents()
	if len(agents) != 1 || agents[0].State == nil || agents[0].State.Label != "游戏中" || agents[0].State.Tone != "good" {
		t.Fatalf("viewer agents = %+v", agents)
	}
	firstSince := agents[0].State.Since
	if firstSince == 0 {
		t.Fatal("expected Since to be set")
	}

	// 3. Repeating the identical state does NOT trigger redundant broadcast and preserves Since.
	time.Sleep(15 * time.Millisecond)
	out2 := postState(`{"states":{"pc1":{"label":"游戏中","tone":"good","detail":"检测到主界面","rule":"r1","confidence":0.92}}}`)
	if out2["changed"] != false {
		t.Fatalf("expected changed=false on identical report, got %+v", out2)
	}
	cur := s.Agents()
	if cur[0].State.Since != firstSince {
		t.Fatalf("Since changed from %d to %d", firstSince, cur[0].State.Since)
	}

	// 4. GET /api/state/agents includes the current state.
	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state/agents?token=sttok", nil)
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var listResp struct {
		Agents []proto.AgentView `json:"agents"`
	}
	_ = json.NewDecoder(res2.Body).Decode(&listResp)
	_ = res2.Body.Close()
	if len(listResp.Agents) != 1 || listResp.Agents[0].State == nil || listResp.Agents[0].State.Label != "游戏中" {
		t.Fatalf("api agents = %+v", listResp.Agents)
	}

	// 5. Clearing state via empty label broadcasts nil state.
	out3 := postState(`{"agent":"pc1","state":{"label":""}}`)
	if out3["changed"] != true {
		t.Fatalf("expected changed=true on clear, got %+v", out3)
	}
	agents = readAgents()
	if agents[0].State != nil {
		t.Fatalf("expected nil state after clear, got %+v", agents[0].State)
	}
}
