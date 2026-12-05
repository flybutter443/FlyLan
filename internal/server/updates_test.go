package server

import (
	"fmt"
	"testing"

	"github.com/flybutter443/FlyLan/internal/proto"
)

func addAgent(s *Server, id, version, addr string, lan bool) *conn {
	c := newConn()
	c.id = id
	info := proto.AgentInfo{ID: id, Name: id, Version: version}
	if lan {
		info.LAN = []string{"192.168.1." + id[1:] + ":9302"}
	}
	s.agents[id] = c
	s.known[id] = &proto.AgentView{AgentInfo: info, Online: true, Addr: addr}
	return c
}

func updateMsg(c *conn) *proto.Message {
	for {
		select {
		case m := <-c.send:
			if m.Type == proto.TypeUpdate {
				return &m
			}
		default:
			return nil
		}
	}
}

func TestDispatchCloudThenLAN(t *testing.T) {
	s := New(Config{DataDir: t.TempDir(), AgentVersion: "0.4.1"})
	conns := map[string]*conn{}
	s.mu.Lock()
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("a%d", i)
		conns[id] = addAgent(s, id, "0.4.0", "39.1.2.3", true)
	}
	conns["old"] = addAgent(s, "old", "0.3.2", "39.1.2.3", false)
	conns["far"] = addAgent(s, "a9", "0.4.0", "88.8.8.8", true) // another site
	s.dispatchLocked()
	s.mu.Unlock()

	cloud := 0
	for id, c := range conns {
		if m := updateMsg(c); m != nil {
			if len(m.Peers) != 0 {
				t.Fatalf("%s got peers before anyone had the version", id)
			}
			cloud++
		}
	}
	if cloud != cloudSlots {
		t.Fatalf("%d agents fetch from the center at once, want %d", cloud, cloudSlots)
	}

	// One finishes: it reconnects on the new version.
	s.mu.Lock()
	var done string
	for id := range s.updates {
		done = id
		break
	}
	s.known[done].Version = "0.4.1"
	delete(s.updates, done)
	s.dispatchLocked()
	s.mu.Unlock()

	lanJobs := 0
	for id, c := range conns {
		m := updateMsg(c)
		if m == nil {
			continue
		}
		switch id {
		case "old":
			t.Fatal("old agent got a slot; the free center slot belongs to a9 (sorted first)")
		case "far":
			if len(m.Peers) != 0 {
				t.Fatal("agent on another site was given this site's peers")
			}
		default:
			if len(m.Peers) == 0 || m.Peers[0] != s.known[done].LAN[0] {
				t.Fatalf("%s: peers %v, want %v", id, m.Peers, s.known[done].LAN)
			}
			lanJobs++
		}
	}
	if lanJobs != 4 { // a1..a6 minus the finished one and the one still on the center
		t.Fatalf("%d agents sent to the LAN peer, want 4", lanJobs)
	}
	if st := s.known["old"].UpdateStatus; st != "排队等待更新" {
		t.Fatalf("old agent status %q", st)
	}
}

// Agents too old to update themselves must not take the center slots:
// they never answer, and the ones that can update would wait forever.
func TestDispatchSkipsAgentsThatCannotUpdate(t *testing.T) {
	s := New(Config{DataDir: t.TempDir(), AgentVersion: "0.4.2"})
	s.mu.Lock()
	o1 := addAgent(s, "a1", "0.2.0", "14.1.1.1", false)
	o2 := addAgent(s, "a2", "0.2.0", "14.1.1.1", false)
	n1 := addAgent(s, "a3", "0.4.1", "14.1.1.1", true)
	n2 := addAgent(s, "a4", "0.4.1", "14.1.1.1", true)
	s.dispatchLocked()
	s.mu.Unlock()
	if updateMsg(o1) != nil || updateMsg(o2) != nil {
		t.Fatal("0.2.0 agents were told to update")
	}
	if updateMsg(n1) == nil || updateMsg(n2) == nil {
		t.Fatal("0.4.1 agents did not get the update")
	}
	for v, want := range map[string]bool{"0.2.0": false, "0.2.9": false, "0.3.0": true, "0.4.1": true, "1.0.0": true, "dev": false, "": false, "0.3.0-pre.1": true} {
		if selfUpdating(v) != want {
			t.Errorf("selfUpdating(%q) = %v", v, !want)
		}
	}
}
