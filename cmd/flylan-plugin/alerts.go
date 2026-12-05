package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
	"github.com/flybutter443/FlyLan/sdk/kernel"
)

// 掉线提醒 (0.11.0): a PC that was online and drops off during the 提醒时段
// for longer than the grace minutes gets a 消息中心 message (closed again
// when it comes back) and rings once. A PC that never came online since the
// plugin started (switched off for the night, center just restarted) is not
// a drop and stays quiet.

// shopZone is the shops' clock (mainland China, no daylight saving).
var shopZone = time.FixedZone("UTC+8", 8*3600)

const (
	alertEvery        = 30 * time.Second
	defaultGraceMin   = 3
	soundOffline      = "pc_offline"
	offlineMessageKey = "offline:"
)

type alertSettings struct {
	Enabled  bool     `json:"enabled"`
	From     string   `json:"from"` // "HH:MM"; From == To (both empty) = all day
	To       string   `json:"to"`
	GraceMin int      `json:"graceMin"`
	Skip     []string `json:"skip,omitempty"` // agent ids never reported
}

type alerter struct {
	dir    string
	agents func() []proto.AgentView
	now    func() time.Time
	sync   func(context.Context, []kernel.Message) error
	ring   func(context.Context, kernel.Ring) error

	mu         sync.Mutex
	set        alertSettings
	seenOnline map[string]bool
	rung       map[string]bool // "id@drop" rung already
	synced     string          // the messages last handed to the kernel ("-" = never)
	syncErr    string
	active     []alertView // the PCs reported right now
}

type alertView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Since int64  `json:"since"` // unix ms of the drop
}

func newAlerter(dir string, agents func() []proto.AgentView) *alerter {
	a := &alerter{dir: dir, agents: agents, now: time.Now, seenOnline: map[string]bool{}, rung: map[string]bool{}, synced: "-",
		set:  alertSettings{GraceMin: defaultGraceMin},
		sync: func(ctx context.Context, m []kernel.Message) error { return kernel.SyncMessages(ctx, m) },
		ring: func(ctx context.Context, r kernel.Ring) error { _, err := kernel.RingSound(ctx, r); return err }}
	if b, err := os.ReadFile(a.path()); err == nil {
		_ = json.Unmarshal(b, &a.set)
	}
	if a.set.GraceMin <= 0 {
		a.set.GraceMin = defaultGraceMin
	}
	return a
}

func (a *alerter) path() string { return filepath.Join(a.dir, "alerts.json") }

func (a *alerter) run(ctx context.Context) {
	t := time.NewTicker(alertEvery)
	defer t.Stop()
	for {
		a.check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// parseClock reads "HH:MM" as minutes after midnight.
func parseClock(s string) (int, bool) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 || len(m) != 2 {
		return 0, false
	}
	return hh*60 + mm, true
}

// inPeriod: is t inside From–To (shop clock)? A period may cross midnight
// (10:00–02:00); equal ends mean all day.
func (s alertSettings) inPeriod(t time.Time) bool {
	from, ok1 := parseClock(s.From)
	to, ok2 := parseClock(s.To)
	if !ok1 || !ok2 || from == to {
		return true
	}
	lt := t.In(shopZone)
	m := lt.Hour()*60 + lt.Minute()
	if from < to {
		return m >= from && m < to
	}
	return m >= from || m < to
}

func displayName(v proto.AgentView) string {
	if v.Alias != "" {
		return v.Alias
	}
	if v.Name != "" {
		return v.Name
	}
	return v.ID
}

// check looks at every PC once and hands the kernel what changed.
func (a *alerter) check(ctx context.Context) {
	now := a.now()
	list := a.agents()
	a.mu.Lock()
	set := a.set
	skip := map[string]bool{}
	for _, id := range set.Skip {
		skip[id] = true
	}
	var msgs []kernel.Message
	var rings []kernel.Ring
	var active []alertView
	known := map[string]bool{}
	for _, v := range list {
		known[v.ID] = true
		if v.Online {
			a.seenOnline[v.ID] = true
			continue
		}
		if !a.seenOnline[v.ID] || v.LastSeen == 0 || !set.Enabled || skip[v.ID] {
			continue
		}
		drop := time.UnixMilli(v.LastSeen)
		if !set.inPeriod(drop) || now.Sub(drop) < time.Duration(set.GraceMin)*time.Minute {
			continue
		}
		name := displayName(v)
		active = append(active, alertView{ID: v.ID, Name: name, Since: v.LastSeen})
		at := drop.In(shopZone).Format("15:04")
		if drop.In(shopZone).YearDay() != now.In(shopZone).YearDay() {
			at = drop.In(shopZone).Format("1月2日 15:04")
		}
		msgs = append(msgs, kernel.Message{Key: offlineMessageKey + v.ID, Kind: "screen.offline", Level: "warn",
			Title: "电脑「" + name + "」掉线了",
			Body:  at + " 起离线。可能是死机、断网或被关机了，恢复在线后这条会自动消失。",
			Link:  "/plugins/fly.lan"})
		key := v.ID + "@" + strconv.FormatInt(v.LastSeen, 10)
		if !a.rung[key] {
			rings = append(rings, kernel.Ring{Event: soundOffline, Key: key, Subject: "screen:" + v.ID,
				Title: "电脑掉线", Detail: name, OccurredAt: drop})
		}
	}
	for id := range a.seenOnline {
		if !known[id] {
			delete(a.seenOnline, id) // removed from the wall
		}
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Key < msgs[j].Key })
	a.active = active
	b, _ := json.Marshal(msgs)
	changed := string(b) != a.synced
	a.mu.Unlock()

	if changed {
		if msgs == nil {
			msgs = []kernel.Message{}
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := a.sync(cctx, msgs)
		cancel()
		a.mu.Lock()
		if err != nil {
			a.syncErr = err.Error()
			log.Printf("掉线提醒: 消息中心: %v", err)
		} else {
			a.synced, a.syncErr = string(b), ""
		}
		a.mu.Unlock()
	}
	for _, r := range rings {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := a.ring(cctx, r)
		cancel()
		if err != nil {
			log.Printf("掉线提醒: 铃声: %v", err)
			continue // tried again next check
		}
		a.mu.Lock()
		a.rung[r.Key] = true
		a.mu.Unlock()
	}
}

// state is what the console page shows.
func (a *alerter) state() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	skip := a.set.Skip
	if skip == nil {
		skip = []string{}
	}
	active := a.active
	if active == nil {
		active = []alertView{}
	}
	return map[string]any{"enabled": a.set.Enabled, "from": a.set.From, "to": a.set.To, "graceMin": a.set.GraceMin,
		"skip": skip, "active": active, "error": a.syncErr}
}

// update saves new settings and checks at once.
func (a *alerter) update(ctx context.Context, in alertSettings) error {
	in.From, in.To = strings.TrimSpace(in.From), strings.TrimSpace(in.To)
	if in.From != "" || in.To != "" {
		if _, ok := parseClock(in.From); !ok {
			return errors.New("开始时间要写成 10:00 这样")
		}
		if _, ok := parseClock(in.To); !ok {
			return errors.New("结束时间要写成 02:00 这样")
		}
	}
	if in.GraceMin < 1 || in.GraceMin > 120 {
		return fmt.Errorf("掉线多久才提醒：1 到 120 分钟")
	}
	seen := map[string]bool{}
	var skip []string
	for _, id := range in.Skip {
		id = strings.TrimSpace(id)
		if id != "" && len(id) <= 128 && !seen[id] {
			seen[id] = true
			skip = append(skip, id)
		}
	}
	in.Skip = skip
	b, _ := json.MarshalIndent(in, "", "  ")
	tmp := a.path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.path()); err != nil {
		return err
	}
	a.mu.Lock()
	a.set = in
	a.mu.Unlock()
	a.check(ctx)
	return nil
}
