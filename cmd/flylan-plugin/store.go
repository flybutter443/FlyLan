package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	scopeView    = "view"    // open the wall
	scopeControl = "control" // open the wall with keyboard and mouse
	scopeAgent   = "agent"   // download the agent installer
)

// Wall links stay valid while they are used: a wall left open on a big
// screen keeps working, a link nobody opened for a week stops.
const (
	viewIdle  = 7 * 24 * time.Hour
	viewMax   = 90 * 24 * time.Hour
	agentLife = time.Hour
	// Control links are for the person at the console right now: they
	// lapse after a quiet half day and live a week at most.
	controlIdle = 12 * time.Hour
	controlMax  = 7 * 24 * time.Hour
)

type ticket struct {
	Scope    string    `json:"scope"`
	Origin   string    `json:"origin,omitempty"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"lastUsed"`
}

// tickets are stored by hash so the data file alone opens nothing.
type tickets struct {
	path  string
	mu    sync.Mutex
	items map[string]*ticket
	saved time.Time
}

func loadTickets(dir string) *tickets {
	t := &tickets{path: filepath.Join(dir, "tickets.json"), items: map[string]*ticket{}}
	if b, err := os.ReadFile(t.path); err == nil {
		_ = json.Unmarshal(b, &t.items)
	}
	return t
}

func hashTicket(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (t *tickets) issue(scope, origin string) (string, error) {
	raw, err := randomHex(24)
	if err != nil {
		return "", err
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	t.items[hashTicket(raw)] = &ticket{Scope: scope, Origin: origin, Created: now, LastUsed: now}
	t.saveLocked()
	return raw, nil
}

func (t *tickets) valid(k *ticket, now time.Time) bool {
	switch k.Scope {
	case scopeView:
		return now.Sub(k.LastUsed) < viewIdle && now.Sub(k.Created) < viewMax
	case scopeControl:
		return now.Sub(k.LastUsed) < controlIdle && now.Sub(k.Created) < controlMax
	case scopeAgent:
		return now.Sub(k.Created) < agentLife
	}
	return false
}

// use checks a ticket of the given scope and records the use.
func (t *tickets) use(raw, scope string) bool {
	_, ok := t.lookup(raw, scope)
	return ok
}

func (t *tickets) lookup(raw, scope string) (ticket, bool) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.items[hashTicket(raw)]
	if k == nil || k.Scope != scope || !t.valid(k, now) {
		return ticket{}, false
	}
	k.LastUsed = now
	if now.Sub(t.saved) > time.Minute {
		t.saveLocked()
	}
	return *k, true
}

// peek checks a ticket without recording a use.
func (t *tickets) peek(raw, scope string) (ticket, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.items[hashTicket(raw)]
	if k == nil || k.Scope != scope || !t.valid(k, time.Now()) {
		return ticket{}, false
	}
	return *k, true
}

func (t *tickets) revoke(scopes ...string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for h, k := range t.items {
		if slices.Contains(scopes, k.Scope) {
			delete(t.items, h)
			n++
		}
	}
	t.saveLocked()
	return n
}

func (t *tickets) pruneLocked(now time.Time) {
	for h, k := range t.items {
		if !t.valid(k, now) {
			delete(t.items, h)
		}
	}
}

func (t *tickets) saveLocked() {
	t.saved = time.Now()
	b, _ := json.MarshalIndent(t.items, "", "  ")
	tmp := t.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, t.path)
	}
}

type secrets struct {
	mu         sync.Mutex
	path       string
	AgentToken string `json:"agentToken"`
	// RelaySecret signs the relay's TURN credentials (0.7.0).
	RelaySecret string `json:"relaySecret,omitempty"`
	// StateToken authorises an external state-recognition service to call
	// /api/state/* (1.1.0).
	StateToken string `json:"stateToken,omitempty"`
}

func loadSecrets(dir string) *secrets {
	p := filepath.Join(dir, "secrets.json")
	s := &secrets{path: p}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, s)
	}
	changed := false
	if s.AgentToken == "" {
		if tok, err := randomHex(16); err == nil {
			s.AgentToken, changed = tok, true
		}
	}
	if s.RelaySecret == "" {
		if sec, err := randomHex(32); err == nil {
			s.RelaySecret, changed = sec, true
		}
	}
	if s.StateToken == "" {
		if tok, err := randomHex(24); err == nil {
			s.StateToken, changed = tok, true
		}
	}
	if changed {
		s.saveLocked()
	}
	return s
}

func (s *secrets) saveLocked() {
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

func (s *secrets) stateToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.StateToken
}

func (s *secrets) resetStateToken() (string, error) {
	tok, err := randomHex(24)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.StateToken = tok
	s.saveLocked()
	return tok, nil
}
