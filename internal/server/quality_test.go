package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func TestQualitySettings(t *testing.T) {
	dir, err := os.MkdirTemp("", "swq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { time.Sleep(200 * time.Millisecond); _ = os.RemoveAll(dir) })
	s := New(Config{DataDir: dir, AgentToken: "tok",
		Viewer: func(t string) (bool, bool) { return t == "view" || t == "ctl", t == "ctl" }})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	readType := func(c *websocket.Conn, typ string) proto.Message {
		t.Helper()
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type == typ {
				return m
			}
		}
	}

	agent, _, err := websocket.Dial(ctx, ws+"/ws/agent?token=tok", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.CloseNow()
	_ = wsjson.Write(ctx, agent, proto.Message{Type: proto.TypeHello, Hello: &proto.AgentInfo{ID: "pc1", Version: "0.8.0"}})
	if m := readType(agent, proto.TypeQuality); m.Quality == nil || m.Quality.Low != nil {
		t.Fatalf("first settings %+v", m.Quality)
	}

	view, _, _ := websocket.Dial(ctx, ws+"/ws/viewer?t=view", nil)
	defer view.CloseNow()
	if w := readType(view, proto.TypeWelcome); w.Quality == nil {
		t.Fatal("welcome without settings")
	}
	want := proto.Quality{Low: &proto.ProfileSpec{Width: 1280, FPS: 20, Kbps: 3000}}
	_ = wsjson.Write(ctx, view, proto.Message{Type: proto.TypeQuality, Quality: &want})
	if m := readType(view, proto.TypeQuality); m.Error == "" {
		t.Fatal("a view-only link changed the settings")
	}

	ctl, _, _ := websocket.Dial(ctx, ws+"/ws/viewer?t=ctl", nil)
	defer ctl.CloseNow()
	readType(ctl, proto.TypeWelcome)
	bad := proto.Quality{High: &proto.ProfileSpec{Width: 1920, FPS: 240, Kbps: 8000}}
	_ = wsjson.Write(ctx, ctl, proto.Message{Type: proto.TypeQuality, Quality: &bad})
	if m := readType(ctl, proto.TypeQuality); m.Error == "" {
		t.Fatal("240 fps accepted")
	}
	_ = wsjson.Write(ctx, ctl, proto.Message{Type: proto.TypeQuality, Quality: &want})
	for _, c := range []*websocket.Conn{agent, view, ctl} {
		if m := readType(c, proto.TypeQuality); m.Error != "" || m.Quality == nil || m.Quality.Low == nil || *m.Quality.Low != *want.Low {
			t.Fatalf("pushed %+v", m)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "quality.json")); err != nil {
		t.Fatal(err)
	}
	s2 := New(Config{DataDir: dir, AgentToken: "tok"})
	if q := s2.Quality(); q.Low == nil || q.Low.Width != 1280 {
		t.Fatalf("not reloaded: %+v", q)
	}
}

func TestPCQuality(t *testing.T) {
	dir, err := os.MkdirTemp("", "swpq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { time.Sleep(200 * time.Millisecond); _ = os.RemoveAll(dir) })
	s := New(Config{DataDir: dir, AgentToken: "tok", Viewer: func(t string) (bool, bool) { return t == "ctl", true }})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	readType := func(c *websocket.Conn, typ string) proto.Message {
		t.Helper()
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type == typ {
				return m
			}
		}
	}
	dial := func(id string) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, ws+"/ws/agent?token=tok", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = wsjson.Write(ctx, c, proto.Message{Type: proto.TypeHello, Hello: &proto.AgentInfo{ID: id, Version: "0.9.0"}})
		readType(c, proto.TypeQuality)
		return c
	}
	pc1, pc2 := dial("pc1"), dial("pc2")
	defer pc1.CloseNow()
	defer pc2.CloseNow()
	v, _, _ := websocket.Dial(ctx, ws+"/ws/viewer?t=ctl", nil)
	defer v.CloseNow()
	readType(v, proto.TypeWelcome)

	// Unknown PC refused.
	_ = wsjson.Write(ctx, v, proto.Message{Type: proto.TypeQuality, Agent: "nope", Quality: &proto.Quality{Low: &proto.ProfileSpec{FPS: 10}}})
	if m := readType(v, proto.TypeQuality); m.Error == "" {
		t.Fatal("unknown PC accepted")
	}
	// pc1 alone: 10 fps on the wall, the rest from the defaults.
	_ = wsjson.Write(ctx, v, proto.Message{Type: proto.TypeQuality, Agent: "pc1", Quality: &proto.Quality{Low: &proto.ProfileSpec{FPS: 10}}})
	if m := readType(pc1, proto.TypeQuality); *m.Quality.Low != (proto.ProfileSpec{Width: 960, FPS: 10, Kbps: 2000}) {
		t.Fatalf("pc1 got %+v", *m.Quality.Low)
	}
	if m := readType(v, proto.TypeQuality); m.QualityPCs["pc1"].Low == nil || m.QualityPCs["pc1"].Low.FPS != 10 {
		t.Fatalf("viewer got %+v", m.QualityPCs)
	}
	// All PCs: 720p 3 Mbps; pc1 keeps its 10 fps on top.
	all := proto.Quality{Low: &proto.ProfileSpec{Width: 1280, FPS: 30, Kbps: 3000}}
	_ = wsjson.Write(ctx, v, proto.Message{Type: proto.TypeQuality, Quality: &all})
	if m := readType(pc1, proto.TypeQuality); *m.Quality.Low != (proto.ProfileSpec{Width: 1280, FPS: 10, Kbps: 3000}) {
		t.Fatalf("pc1 merged %+v", *m.Quality.Low)
	}
	if m := readType(pc2, proto.TypeQuality); *m.Quality.Low != *all.Low {
		t.Fatalf("pc2 %+v", *m.Quality.Low)
	}
	readType(v, proto.TypeQuality)
	// Reload keeps both.
	s2 := New(Config{DataDir: dir, AgentToken: "tok"})
	if s2.Quality().Low.Width != 1280 || s2.PCQuality("pc1").Low.FPS != 10 {
		t.Fatal("not reloaded")
	}
	// An empty single-PC setting drops it: pc1 follows all PCs again.
	_ = wsjson.Write(ctx, v, proto.Message{Type: proto.TypeQuality, Agent: "pc1", Quality: &proto.Quality{}})
	if m := readType(pc1, proto.TypeQuality); *m.Quality.Low != *all.Low {
		t.Fatalf("pc1 after drop %+v", *m.Quality.Low)
	}
	if m := readType(v, proto.TypeQuality); len(m.QualityPCs) != 0 {
		t.Fatalf("still %+v", m.QualityPCs)
	}
	// Removing an offline PC drops its settings too.
	_ = wsjson.Write(ctx, v, proto.Message{Type: proto.TypeQuality, Agent: "pc2", Quality: &proto.Quality{High: &proto.ProfileSpec{FPS: 30}}})
	readType(v, proto.TypeQuality)
	pc2.CloseNow()
	time.Sleep(300 * time.Millisecond)
	if !s.Forget("pc2") {
		t.Fatal("forget")
	}
	if q := s.PCQuality("pc2"); q.High != nil {
		t.Fatal("removed PC kept its settings")
	}
}
