package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
	"github.com/flybutter443/FlyLan/sdk/kernel"
)

type fakeKernel struct {
	syncs [][]kernel.Message
	rings []kernel.Ring
}

func newTestAlerter(t *testing.T, agents *[]proto.AgentView, now *time.Time) (*alerter, *fakeKernel) {
	k := &fakeKernel{}
	a := newAlerter(t.TempDir(), func() []proto.AgentView { return *agents })
	a.now = func() time.Time { return *now }
	a.sync = func(_ context.Context, m []kernel.Message) error { k.syncs = append(k.syncs, m); return nil }
	a.ring = func(_ context.Context, r kernel.Ring) error { k.rings = append(k.rings, r); return nil }
	return a, k
}

func pc(id string, online bool, last time.Time) proto.AgentView {
	return proto.AgentView{AgentInfo: proto.AgentInfo{ID: id, Name: "PC-" + id}, Online: online, LastSeen: last.UnixMilli()}
}

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, shopZone)
	if err != nil {
		panic(err)
	}
	return t
}

func TestInPeriod(t *testing.T) {
	night := alertSettings{From: "10:00", To: "02:00"}
	day := alertSettings{From: "09:30", To: "18:00"}
	for _, c := range []struct {
		s    alertSettings
		when string
		want bool
	}{
		{night, "2026-11-24 09:59", false}, {night, "2026-11-24 10:00", true}, {night, "2026-11-24 23:30", true},
		{night, "2026-11-25 01:59", true}, {night, "2026-11-25 02:00", false},
		{day, "2026-11-24 09:29", false}, {day, "2026-11-24 12:00", true}, {day, "2026-11-24 18:00", false},
		{alertSettings{}, "2026-11-24 04:00", true},
	} {
		if got := c.s.inPeriod(at(c.when)); got != c.want {
			t.Errorf("%+v at %s: %v", c.s, c.when, got)
		}
	}
	// The shop clock, whatever the server's zone.
	if !night.inPeriod(at("2026-11-24 23:30").UTC()) {
		t.Error("UTC time not read in the shop's zone")
	}
}

func TestOfflineAlerts(t *testing.T) {
	now := at("2026-11-24 14:00")
	agents := []proto.AgentView{pc("a", true, now), pc("b", false, at("2026-11-24 09:00"))}
	a, k := newTestAlerter(t, &agents, &now)
	ctx := context.Background()

	// Off by default: nothing reported, the kernel is told once (empty).
	a.check(ctx)
	a.check(ctx)
	if len(k.syncs) != 1 || len(k.syncs[0]) != 0 || len(k.rings) != 0 {
		t.Fatalf("disabled: %+v %+v", k.syncs, k.rings)
	}
	if err := a.update(ctx, alertSettings{Enabled: true, From: "10:00", To: "02:00", GraceMin: 3}); err != nil {
		t.Fatal(err)
	}

	// a drops at 14:00; b was never online since we started: not a drop.
	agents[0] = pc("a", false, now)
	now = now.Add(2 * time.Minute)
	a.check(ctx)
	if len(k.rings) != 0 || len(a.state()["active"].([]alertView)) != 0 {
		t.Fatal("reported before the grace minutes")
	}
	now = now.Add(time.Minute)
	a.check(ctx)
	last := k.syncs[len(k.syncs)-1]
	if len(last) != 1 || last[0].Key != "offline:a" || !strings.Contains(last[0].Title, "PC-a") || !strings.Contains(last[0].Body, "14:00 起离线") || last[0].Link != "/plugins/fly.lan" {
		t.Fatalf("message %+v", last)
	}
	if len(k.rings) != 1 || k.rings[0].Event != "pc_offline" || k.rings[0].Detail != "PC-a" {
		t.Fatalf("ring %+v", k.rings)
	}
	n := len(k.syncs)
	a.check(ctx)
	if len(k.syncs) != n || len(k.rings) != 1 {
		t.Fatal("same state sent or rung again")
	}

	// Back online: the message goes (resolved), a later drop rings again.
	agents[0] = pc("a", true, now)
	a.check(ctx)
	if last := k.syncs[len(k.syncs)-1]; len(last) != 0 {
		t.Fatalf("still reported %+v", last)
	}
	agents[0] = pc("a", false, now)
	now = now.Add(5 * time.Minute)
	a.check(ctx)
	if len(k.rings) != 2 {
		t.Fatalf("second drop rang %d times in all", len(k.rings))
	}

	// Skipped PCs and drops outside the period stay quiet.
	if err := a.update(ctx, alertSettings{Enabled: true, From: "10:00", To: "02:00", GraceMin: 3, Skip: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if last := k.syncs[len(k.syncs)-1]; len(last) != 0 {
		t.Fatalf("skipped PC reported %+v", last)
	}
	_ = a.update(ctx, alertSettings{Enabled: true, From: "10:00", To: "02:00", GraceMin: 3})
	agents[0] = pc("a", true, now)
	a.check(ctx)
	agents[0] = pc("a", false, at("2026-11-25 03:00")) // shut down after closing
	now = at("2026-11-25 03:30")
	a.check(ctx)
	if last := k.syncs[len(k.syncs)-1]; len(last) != 0 {
		t.Fatalf("drop after closing reported %+v", last)
	}

	// Settings survive a restart.
	b := newAlerter(a.dir, func() []proto.AgentView { return nil })
	if !b.set.Enabled || b.set.From != "10:00" || b.set.GraceMin != 3 {
		t.Fatalf("reloaded %+v", b.set)
	}
}

func TestAlertSettingsValidation(t *testing.T) {
	now := at("2026-11-24 14:00")
	var agents []proto.AgentView
	a, _ := newTestAlerter(t, &agents, &now)
	for _, bad := range []alertSettings{
		{Enabled: true, From: "25:00", To: "02:00", GraceMin: 3},
		{Enabled: true, From: "10:00", To: "", GraceMin: 3},
		{Enabled: true, GraceMin: 0},
		{Enabled: true, GraceMin: 500},
	} {
		if err := a.update(context.Background(), bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if err := a.update(context.Background(), alertSettings{Enabled: true, GraceMin: 5, Skip: []string{"x", "x", " "}}); err != nil || len(a.set.Skip) != 1 {
		t.Fatalf("%v %+v", err, a.set)
	}
}
