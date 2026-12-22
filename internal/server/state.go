package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

const (
	snapTimeout  = 5 * time.Second
	snapCacheTTL = 300 * time.Millisecond
)

type snapWaiter struct {
	agent string
	ch    chan snapResult
}

type snapResult struct {
	snap *proto.Snap
	err  string
}

type cachedSnap struct {
	at   time.Time
	snap *proto.Snap
	jpeg []byte
}

func (s *Server) stateOK(r *http.Request) bool {
	if s.cfg.StateAuth == nil {
		return false
	}
	tok := strings.TrimSpace(r.URL.Query().Get("token"))
	if tok == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			tok = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return tok != "" && s.cfg.StateAuth(tok)
}

func (s *Server) serveStateAgents(w http.ResponseWriter, r *http.Request) {
	if !s.stateOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"agents": s.Agents()})
}

func (s *Server) serveStateSnap(w http.ResponseWriter, r *http.Request) {
	if !s.stateOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	agentID := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agentID == "" {
		http.Error(w, "missing agent", http.StatusBadRequest)
		return
	}
	width, _ := strconv.Atoi(r.URL.Query().Get("w"))
	quality, _ := strconv.Atoi(r.URL.Query().Get("q"))
	if width <= 0 {
		width = 960
	} else if width < 160 {
		width = 160
	} else if width > 1920 {
		width = 1920
	}
	if quality <= 0 {
		quality = 75
	} else if quality < 30 {
		quality = 30
	} else if quality > 95 {
		quality = 95
	}

	snap, raw, err := s.CaptureSnap(r.Context(), agentID, width, quality)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, errAgentOffline) {
			code = http.StatusNotFound
		} else if errors.Is(err, context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agent":   agentID,
			"w":       snap.Width,
			"h":       snap.Height,
			"desktop": snap.Desktop,
			"window":  snap.Window,
			"jpeg":    snap.JPEG,
		})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-ScreenWall-Width", strconv.Itoa(snap.Width))
	w.Header().Set("X-ScreenWall-Height", strconv.Itoa(snap.Height))
	if snap.Desktop != "" {
		w.Header().Set("X-ScreenWall-Desktop", url.QueryEscape(snap.Desktop))
	}
	if snap.Window != "" {
		w.Header().Set("X-ScreenWall-Window", url.QueryEscape(snap.Window))
	}
	_, _ = w.Write(raw)
}

var errAgentOffline = errors.New("agent offline")

// CaptureSnap asks an online agent for one still JPEG frame over its existing
// signalling WebSocket and returns the reply plus decoded JPEG bytes.
func (s *Server) CaptureSnap(ctx context.Context, agentID string, width, quality int) (*proto.Snap, []byte, error) {
	cacheKey := agentID + ":" + strconv.Itoa(width) + ":" + strconv.Itoa(quality)
	now := time.Now()

	s.mu.Lock()
	if c, ok := s.snapCache[cacheKey]; ok && now.Sub(c.at) < snapCacheTTL {
		s.mu.Unlock()
		return c.snap, c.jpeg, nil
	}
	a := s.agents[agentID]
	if a == nil {
		s.mu.Unlock()
		return nil, nil, errAgentOffline
	}
	reqID := randomID()
	waiter := &snapWaiter{agent: agentID, ch: make(chan snapResult, 1)}
	s.snaps[reqID] = waiter
	a.post(proto.Message{
		Type:    proto.TypeSnap,
		Session: reqID,
		Snap:    &proto.Snap{Width: width, Quality: quality},
	})
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.snaps, reqID)
		s.mu.Unlock()
	}()

	tctx, cancel := context.WithTimeout(ctx, snapTimeout)
	defer cancel()

	select {
	case <-tctx.Done():
		return nil, nil, tctx.Err()
	case res := <-waiter.ch:
		if res.err != "" {
			return nil, nil, errors.New(res.err)
		}
		if res.snap == nil || res.snap.JPEG == "" {
			return nil, nil, errors.New("empty snapshot reply")
		}
		raw, err := base64.StdEncoding.DecodeString(res.snap.JPEG)
		if err != nil {
			return nil, nil, err
		}
		s.mu.Lock()
		s.snapCache[cacheKey] = cachedSnap{at: time.Now(), snap: res.snap, jpeg: raw}
		s.mu.Unlock()
		return res.snap, raw, nil
	}
}

func (s *Server) deliverSnapLocked(agentID string, m proto.Message) {
	w := s.snaps[m.Session]
	if w == nil || w.agent != agentID {
		return
	}
	delete(s.snaps, m.Session)
	select {
	case w.ch <- snapResult{snap: m.Snap, err: m.Error}:
	default:
	}
}

func (s *Server) failAgentSnapsLocked(agentID string) {
	for id, w := range s.snaps {
		if w.agent == agentID {
			delete(s.snaps, id)
			select {
			case w.ch <- snapResult{err: errAgentOffline.Error()}:
			default:
			}
		}
	}
	prefix := agentID + ":"
	for k := range s.snapCache {
		if strings.HasPrefix(k, prefix) {
			delete(s.snapCache, k)
		}
	}
}

func (s *Server) serveStateReport(w http.ResponseWriter, r *http.Request) {
	if !s.stateOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var body struct {
		Agent  string                    `json:"agent"`
		State  *proto.PCState            `json:"state"`
		States map[string]*proto.PCState `json:"states"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	updates := body.States
	if updates == nil {
		updates = map[string]*proto.PCState{}
	}
	if body.Agent != "" {
		updates[body.Agent] = body.State
	}
	updated, changed := s.UpdateStates(updates)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"updated": updated,
		"changed": changed,
	})
}

func clipRunes(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func sanitizeState(in *proto.PCState, prev *proto.PCState, now int64) *proto.PCState {
	if in == nil {
		return nil
	}
	label := clipRunes(in.Label, 32)
	if label == "" {
		return nil
	}
	conf := in.Confidence
	if conf < 0 {
		conf = 0
	} else if conf > 1 {
		conf = 1
	}
	since := now
	if prev != nil && prev.Label == label && prev.Since > 0 {
		since = prev.Since
	} else if in.Since > 0 {
		since = in.Since
	}
	return &proto.PCState{
		Label:      label,
		Tone:       proto.NormalizeTone(in.Tone),
		Detail:     clipRunes(in.Detail, 160),
		Rule:       clipRunes(in.Rule, 64),
		Confidence: conf,
		Since:      since,
		UpdatedAt:  now,
	}
}

func sameVisibleState(a, b *proto.PCState) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Label == b.Label && a.Tone == b.Tone && a.Detail == b.Detail && a.Rule == b.Rule && a.Confidence == b.Confidence
}

// UpdateStates applies recognised state updates for online agents and
// broadcasts to wall viewers only when any visible state changed.
func (s *Server) UpdateStates(updates map[string]*proto.PCState) (updated int, changed bool) {
	now := time.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, raw := range updates {
		v := s.known[id]
		if v == nil || !v.Online {
			continue
		}
		next := sanitizeState(raw, v.State, now)
		if !sameVisibleState(v.State, next) {
			changed = true
		}
		v.State = next
		updated++
	}
	if changed {
		s.broadcastLocked()
	}
	return updated, changed
}
