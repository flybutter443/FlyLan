// Package server is the wall's signalling hub and web page. It never touches
// video: agents and browsers exchange WebRTC offers and answers through it
// and then stream to each other directly over the LAN.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/flybutter443/FlyLan/internal/proto"
)

//go:embed web
var webFS embed.FS

type Config struct {
	DataDir    string
	AgentToken string // agents present it in ?token=
	// Viewer checks the ticket a wall page carries in ?t= (page and
	// /ws/viewer) and says whether it also allows keyboard and mouse.
	// Tickets travel in the URL because the page may run on an opaque
	// origin (FlyButter /p/ gateway) where cookies do not work.
	Viewer func(ticket string) (ok, control bool)
	// AgentVersion, when set, is the agent build this server hands out;
	// agents reporting another version are asked to update themselves.
	AgentVersion string
	// Routes are extra handlers mounted as is (the plugin's agent download
	// page and zip). Each does its own authorisation.
	Routes map[string]http.HandlerFunc
	// OnChange is called (outside locks) after the agent list changed.
	OnChange func()
	// Relay hands a viewer page the center's STUN/TURN relay (fly.lan).
	// 0.7.0), nil when there is none; AgentICE is what agents get with an
	// outside viewer's offer.
	Relay    func(who string) *proto.Relay
	AgentICE func() []proto.ICEServer
	// StateAuth validates the API token used by an external state-recognition
	// service to fetch agent snapshots and push recognised states (1.1.0).
	StateAuth func(token string) bool
	Logf      func(string, ...any)
}

type Server struct {
	cfg  Config
	logf func(string, ...any)

	mu        sync.Mutex
	known     map[string]*proto.AgentView // every agent ever seen, persisted
	agents    map[string]*conn            // online agents by id
	viewers   map[*conn]struct{}
	sessions  map[string]*session   // server session id → route
	updates   map[string]*updateJob // agents told to update, by id
	snaps     map[string]*snapWaiter
	snapCache map[string]cachedSnap
	execs     map[string]*execWaiter
	saveDue   bool
	quality   proto.Quality            // 画质 settings for all PCs (0.8.0), persisted
	pcs       map[string]proto.Quality // single-PC settings by agent id (0.9.0)
}

type conn struct {
	send    chan proto.Message
	id      string // agent id, for agents
	control bool   // viewer link allows keyboard and mouse
	done    chan struct{}
	cancel  context.CancelFunc
}

func (c *conn) kill() {
	if c.cancel != nil {
		c.cancel()
	}
}

type session struct {
	viewer      *conn
	viewerLocal string // the session id the viewer chose
	agent       string
}

func New(cfg Config) *Server {
	s := &Server{cfg: cfg, logf: cfg.Logf, known: map[string]*proto.AgentView{}, agents: map[string]*conn{},
		viewers: map[*conn]struct{}{}, sessions: map[string]*session{}, updates: map[string]*updateJob{},
		snaps: map[string]*snapWaiter{}, snapCache: map[string]cachedSnap{}, execs: map[string]*execWaiter{}}
	if s.logf == nil {
		s.logf = func(string, ...any) {}
	}
	s.load()
	s.loadQuality()
	if cfg.AgentVersion != "" {
		go func() {
			for range time.Tick(10 * time.Second) {
				s.mu.Lock()
				s.dispatchLocked()
				s.mu.Unlock()
			}
		}()
	}
	return s
}

func (s *Server) qualityFile() string { return filepath.Join(s.cfg.DataDir, "quality.json") }

// qualityFile keeps the settings for all PCs at the top level (the 0.8.0
// format) and the single-PC ones under "pcs".
type qualityFile struct {
	proto.Quality
	PCs map[string]proto.Quality `json:"pcs,omitempty"`
}

func (s *Server) loadQuality() {
	s.pcs = map[string]proto.Quality{}
	b, err := os.ReadFile(s.qualityFile())
	if err != nil {
		return
	}
	var f qualityFile
	if json.Unmarshal(b, &f) != nil {
		return
	}
	if f.Quality.Valid() {
		s.quality = f.Quality
	}
	for id, q := range f.PCs {
		if q.Valid() && q.Clean() {
			s.pcs[id] = q
		}
	}
}

// Quality returns the saved 画质 settings for all PCs (nil entries = agent
// default).
func (s *Server) Quality() proto.Quality {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quality
}

// PCQuality returns one PC's own settings (zero fields follow all PCs).
func (s *Server) PCQuality(id string) proto.Quality {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pcs[id]
}

// SetQuality saves new 画质 settings for all PCs and hands every agent what
// it now runs.
func (s *Server) SetQuality(q proto.Quality) error {
	if !q.Valid() {
		return errors.New("画质设置超出范围")
	}
	q.Clean()
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.quality
	s.quality = q
	if err := s.saveQualityLocked(); err != nil {
		s.quality = old
		return err
	}
	for id, a := range s.agents {
		a.post(s.agentQualityLocked(id))
	}
	s.postQualityLocked()
	s.logf("画质设置已更新")
	return nil
}

// SetPCQuality saves one PC's own settings; an empty q drops them.
func (s *Server) SetPCQuality(id string, q proto.Quality) error {
	if !q.Valid() {
		return errors.New("画质设置超出范围")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known[id] == nil {
		return errors.New("没有这台电脑")
	}
	old, had := s.pcs[id]
	if q.Clean() {
		s.pcs[id] = q
	} else {
		delete(s.pcs, id)
	}
	if err := s.saveQualityLocked(); err != nil {
		if had {
			s.pcs[id] = old
		} else {
			delete(s.pcs, id)
		}
		return err
	}
	if a := s.agents[id]; a != nil {
		a.post(s.agentQualityLocked(id))
	}
	s.postQualityLocked()
	s.logf("画质设置已更新（%s 单独）", id)
	return nil
}

func (s *Server) saveQualityLocked() error {
	b, _ := json.MarshalIndent(qualityFile{Quality: s.quality, PCs: s.pcs}, "", "  ")
	tmp := s.qualityFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.qualityFile())
}

// agentQualityLocked is the quality message for one agent: fully resolved,
// so agents need not know about single-PC settings.
func (s *Server) agentQualityLocked(id string) proto.Message {
	q := proto.Resolve(s.quality, s.pcs[id])
	return proto.Message{Type: proto.TypeQuality, Quality: &q}
}

func (s *Server) qualityMsgLocked(typ string) proto.Message {
	q := s.quality
	pcs := make(map[string]proto.Quality, len(s.pcs))
	for id, v := range s.pcs {
		pcs[id] = v
	}
	return proto.Message{Type: typ, Quality: &q, QualityPCs: pcs}
}

func (s *Server) postQualityLocked() {
	m := s.qualityMsgLocked(proto.TypeQuality)
	for v := range s.viewers {
		v.post(m)
	}
}

// dropPCQualityLocked forgets a removed PC's own settings.
func (s *Server) dropPCQualityLocked(id string) {
	if _, ok := s.pcs[id]; ok {
		delete(s.pcs, id)
		_ = s.saveQualityLocked()
		s.postQualityLocked()
	}
}

func (s *Server) agentsFile() string { return filepath.Join(s.cfg.DataDir, "agents.json") }

func (s *Server) load() {
	b, err := os.ReadFile(s.agentsFile())
	if err != nil {
		return
	}
	var list []proto.AgentView
	if json.Unmarshal(b, &list) == nil {
		for i := range list {
			v := list[i]
			v.Online = false
			v.State = nil
			s.known[v.ID] = &v
		}
	}
}

// save must be called with s.mu held; it writes asynchronously.
func (s *Server) save() {
	list := s.listLocked()
	go func() {
		b, _ := json.MarshalIndent(list, "", "  ")
		tmp := s.agentsFile() + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, s.agentsFile())
		}
	}()
}

func (s *Server) listLocked() []proto.AgentView {
	list := make([]proto.AgentView, 0, len(s.known))
	for _, v := range s.known {
		cp := *v
		if v.State != nil {
			st := *v.State
			cp.State = &st
		}
		list = append(list, cp)
	}
	sort.Slice(list, func(i, j int) bool { return naturalLess(list[i].Display(), list[j].Display()) })
	return list
}

// broadcast must be called with s.mu held.
func (s *Server) broadcastLocked() {
	m := proto.Message{Type: proto.TypeAgents, Agents: s.listLocked()}
	for v := range s.viewers {
		v.post(m)
	}
	if s.cfg.OnChange != nil {
		go s.cfg.OnChange()
	}
}

// Agents is the wall's agent list (online and remembered offline ones).
func (s *Server) Agents() []proto.AgentView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

// ControllingAgents returns IDs of agents that currently have at least one
// active remote-control viewer session (so automation plugins can defer
// instead of fighting a live operator's mouse/keyboard).
func (s *Server) ControllingAgents() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]struct{}{}
	out := make([]string, 0)
	for _, sess := range s.sessions {
		if sess != nil && sess.viewer != nil && sess.viewer.control && sess.agent != "" {
			if _, ok := seen[sess.agent]; !ok {
				seen[sess.agent] = struct{}{}
				out = append(out, sess.agent)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Rename sets the name shown on the wall; empty goes back to the PC's name.
func (s *Server) Rename(id, alias string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.known[id]
	if v == nil {
		return false
	}
	v.Alias = alias
	s.save()
	s.broadcastLocked()
	return true
}

// Forget drops an offline agent from the wall. Online agents stay.
func (s *Server) Forget(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agents[id] != nil || s.known[id] == nil {
		return false
	}
	delete(s.known, id)
	s.dropPCQualityLocked(id)
	s.save()
	s.broadcastLocked()
	return true
}

// Viewers is the number of open wall pages.
func (s *Server) Viewers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.viewers)
}

// DropViewers closes every wall page (after tickets were revoked).
func (s *Server) DropViewers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v := range s.viewers {
		v.kill()
	}
}

func (c *conn) post(m proto.Message) {
	select {
	case c.send <- m:
	case <-c.done:
	default: // a stuck client loses messages instead of blocking the hub
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServer(http.FS(static))
	mux.HandleFunc("/ws/agent", s.serveAgent)
	mux.HandleFunc("/ws/viewer", s.serveViewer)
	mux.HandleFunc("/api/state/agents", s.serveStateAgents)
	mux.HandleFunc("/api/state/snap", s.serveStateSnap)
	mux.HandleFunc("/api/state/report", s.serveStateReport)
	for path, h := range s.cfg.Routes {
		mux.HandleFunc(path, h)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if ok, _ := s.viewerOK(r); !ok {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>FlyLan 局域网远控</title><link rel="icon" type="image/svg+xml" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Cdefs%3E%3ClinearGradient id='g' x1='0' y1='0' x2='1' y2='1'%3E%3Cstop offset='0' stop-color='%2332d583'/%3E%3Cstop offset='1' stop-color='%23039855'/%3E%3C/linearGradient%3E%3C/defs%3E%3Crect width='32' height='32' rx='8' fill='url%28%23g%29'/%3E%3Cg fill='none' stroke='%23fff' stroke-width='2.6' stroke-linecap='round' stroke-linejoin='round'%3E%3Crect x='6.5' y='8' width='19' height='12.5' rx='2'/%3E%3Cpath d='M12 25h8M16 20.5V25'/%3E%3C/g%3E%3C/svg%3E">` +
					`<body style="font:16px/1.6 -apple-system,'Microsoft YaHei',sans-serif;background:#0b0d10;color:#e6e8eb;padding:48px 20px;text-align:center">` +
					`<div style="font-size:20px;font-weight:600;margin-bottom:8px">访问链接已失效</div>` +
					`<div style="color:#8a919c">请回到控制台的「FlyLan 远控」页面重新打开。</div></body>`))
				return
			}
		}
		files.ServeHTTP(w, r)
	})
	return mux
}

// Equal compares secrets in constant time; an empty want never matches.
func Equal(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *Server) viewerOK(r *http.Request) (ok, control bool) {
	t := r.URL.Query().Get("t")
	if t == "" || s.cfg.Viewer == nil {
		return false, false
	}
	return s.cfg.Viewer(t)
}

func newConn() *conn { return &conn{send: make(chan proto.Message, 64), done: make(chan struct{})} }

// pump writes queued messages and pings until the socket fails.
func pump(ctx context.Context, c *websocket.Conn, out *conn) error {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-out.send:
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := wsjson.Write(wctx, c, m)
			cancel()
			if err != nil {
				return err
			}
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return err
			}
		}
	}
}

func (s *Server) serveAgent(w http.ResponseWriter, r *http.Request) {
	if !Equal(r.URL.Query().Get("token"), s.cfg.AgentToken) {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}
	c, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var hello proto.Message
	hctx, hcancel := context.WithTimeout(ctx, 10*time.Second)
	err = wsjson.Read(hctx, c, &hello)
	hcancel()
	if err != nil || hello.Type != proto.TypeHello || hello.Hello == nil || hello.Hello.ID == "" {
		return
	}
	info := *hello.Hello
	if info.Name == "" {
		info.Name = info.ID
	}
	addr := remoteIP(r)
	out := newConn()
	out.id = info.ID
	defer close(out.done)

	s.mu.Lock()
	if old := s.agents[info.ID]; old != nil {
		s.dropAgentLocked(old) // a reconnect replaces the stale socket
	}
	s.agents[info.ID] = out
	out.post(s.agentQualityLocked(info.ID))
	alias := ""
	if old := s.known[info.ID]; old != nil {
		alias = old.Alias
	}
	s.known[info.ID] = &proto.AgentView{AgentInfo: info, Alias: alias, Online: true, Addr: addr, LastSeen: time.Now().UnixMilli()}
	s.save()
	s.broadcastLocked()
	delete(s.updates, info.ID) // a reconnect is a fresh start (or the new version)
	s.dispatchLocked()
	s.mu.Unlock()
	s.logf("agent %s (%s) %s online from %s, encoder %s", info.Name, info.ID, info.Version, addr, info.Encoder)

	errc := make(chan error, 2)
	go func() { errc <- pump(ctx, c, out) }()
	go func() {
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				errc <- err
				return
			}
			s.fromAgent(info.ID, m)
		}
	}()
	err = <-errc

	s.mu.Lock()
	if s.agents[info.ID] == out {
		s.dropAgentLocked(out)
		if v := s.known[info.ID]; v != nil {
			v.Online = false
			v.State = nil
			v.LastSeen = time.Now().UnixMilli()
		}
		s.save()
		s.broadcastLocked()
	}
	s.mu.Unlock()
	s.logf("agent %s offline: %v", info.Name, err)
}

// dropAgentLocked forgets an agent socket and ends its sessions.
func (s *Server) dropAgentLocked(a *conn) {
	if s.agents[a.id] == a {
		delete(s.agents, a.id)
	}
	s.failAgentSnapsLocked(a.id)
	s.failAgentExecsLocked(a.id)
	for id, se := range s.sessions {
		if se.agent == a.id {
			se.viewer.post(proto.Message{Type: proto.TypeClose, Session: se.viewerLocal, Agent: a.id})
			delete(s.sessions, id)
		}
	}
}

func (s *Server) fromAgent(agentID string, m proto.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Type == proto.TypeSnap {
		s.deliverSnapLocked(agentID, m)
		return
	}
	if m.Type == proto.TypeExec {
		s.deliverExecLocked(agentID, m)
		return
	}
	if m.Type == proto.TypeUpdate {
		v := s.known[agentID]
		if v == nil {
			return
		}
		if m.Error != "" {
			if v.UpdateError != m.Error {
				s.logf("agent %s update failed: %s", v.Name, m.Error)
			}
			v.UpdateError, v.UpdateStatus = m.Error, ""
			if j := s.updates[agentID]; j != nil {
				j.failed = time.Now()
			}
			s.save()
			s.broadcastLocked()
			s.dispatchLocked()
			return
		}
		if m.Status != "" && v.UpdateStatus != m.Status {
			v.UpdateStatus = m.Status
			s.broadcastLocked()
		}
		return
	}
	se := s.sessions[m.Session]
	if se == nil || se.agent != agentID {
		return
	}
	switch m.Type {
	case proto.TypeAnswer:
		se.viewer.post(proto.Message{Type: proto.TypeAnswer, Session: se.viewerLocal, Agent: agentID, SDP: m.SDP})
	case proto.TypeError, proto.TypeClose:
		se.viewer.post(proto.Message{Type: m.Type, Session: se.viewerLocal, Agent: agentID, Error: m.Error})
		delete(s.sessions, m.Session)
	}
}

// acceptOpts skips the Origin check: wall pages may run on an opaque origin
// (Origin: null) and nothing here rides on cookies — every socket is
// authorised by its ticket or agent token instead.
var acceptOpts = &websocket.AcceptOptions{InsecureSkipVerify: true}

// CloseExpired is the close code a wall page gets when its ticket is no
// longer valid (a page on an opaque origin cannot read HTTP statuses).
const CloseExpired websocket.StatusCode = 4401

func (s *Server) serveViewer(w http.ResponseWriter, r *http.Request) {
	ok, control := s.viewerOK(r)
	c, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	defer c.CloseNow()
	if !ok {
		_ = c.Close(CloseExpired, "ticket expired")
		return
	}
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := newConn()
	out.cancel = cancel
	out.control = control
	defer close(out.done)

	you := remoteIP(r)
	s.mu.Lock()
	s.viewers[out] = struct{}{}
	welcome := s.qualityMsgLocked(proto.TypeWelcome)
	welcome.Control, welcome.You, welcome.Relay = control, you, s.relayFor(you)
	out.post(welcome)
	out.post(proto.Message{Type: proto.TypeAgents, Agents: s.listLocked()})
	s.mu.Unlock()

	errc := make(chan error, 2)
	go func() { errc <- pump(ctx, c, out) }()
	go func() {
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				errc <- err
				return
			}
			s.fromViewer(out, m)
		}
	}()
	go func() { // fresh relay credentials long before the old ones run out
		t := time.NewTicker(RelayRefresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if rel := s.relayFor(you); rel != nil {
					out.post(proto.Message{Type: proto.TypeRelay, Relay: rel})
				}
			}
		}
	}()
	<-errc

	s.mu.Lock()
	delete(s.viewers, out)
	for id, se := range s.sessions {
		if se.viewer == out {
			if a := s.agents[se.agent]; a != nil {
				a.post(proto.Message{Type: proto.TypeClose, Session: id})
			}
			delete(s.sessions, id)
		}
	}
	s.mu.Unlock()
}

// RelayTTL is how long a wall page's relay credentials last; RelayRefresh
// how often an open page gets new ones.
const (
	RelayTTL     = 24 * time.Hour
	RelayRefresh = 6 * time.Hour
)

func (s *Server) relayFor(who string) *proto.Relay {
	if s.cfg.Relay == nil {
		return nil
	}
	return s.cfg.Relay(who)
}

func (s *Server) fromViewer(v *conn, m proto.Message) {
	if m.Type == proto.TypeQuality {
		// Changes every PC's picture for everyone: control links only.
		var err error
		switch {
		case !v.control:
			err = errors.New("这个链接只能看，不能改画质（要用「可控制」链接）")
		case m.Quality == nil:
			err = errors.New("画质设置是空的")
		case m.Agent != "":
			err = s.SetPCQuality(m.Agent, *m.Quality)
		default:
			err = s.SetQuality(*m.Quality)
		}
		if err != nil {
			v.post(proto.Message{Type: proto.TypeQuality, Error: err.Error()})
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch m.Type {
	case proto.TypeOffer:
		a := s.agents[m.Agent]
		if a == nil {
			v.post(proto.Message{Type: proto.TypeError, Session: m.Session, Agent: m.Agent, Error: "离线"})
			return
		}
		// A viewer re-offering on the same local id replaces its old session.
		for id, se := range s.sessions {
			if se.viewer == v && se.viewerLocal == m.Session {
				if old := s.agents[se.agent]; old != nil {
					old.post(proto.Message{Type: proto.TypeClose, Session: id})
				}
				delete(s.sessions, id)
			}
		}
		id := randomID()
		s.sessions[id] = &session{viewer: v, viewerLocal: m.Session, agent: m.Agent}
		offer := proto.Message{Type: proto.TypeOffer, Session: id, SDP: m.SDP, Control: v.control}
		if m.Mode == "wan" {
			offer.Mode = "wan"
			if s.cfg.AgentICE != nil {
				offer.ICE = s.cfg.AgentICE()
			}
		}
		a.post(offer)
	case proto.TypeForget:
		if s.agents[m.Agent] == nil && s.known[m.Agent] != nil {
			delete(s.known, m.Agent)
			s.dropPCQualityLocked(m.Agent)
			s.save()
			s.broadcastLocked()
		}
	case proto.TypeClose:
		for id, se := range s.sessions {
			if se.viewer == v && se.viewerLocal == m.Session {
				if a := s.agents[se.agent]; a != nil {
					a.post(proto.Message{Type: proto.TypeClose, Session: id})
				}
				delete(s.sessions, id)
			}
		}
	}
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// RandomSecret makes a token or key for first start.
func RandomSecret() string { return randomID() }

// naturalLess sorts "PC-2" before "PC-10".
func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		ca, cb := a[0], b[0]
		if isDigit(ca) && isDigit(cb) {
			na, ra := splitNum(a)
			nb, rb := splitNum(b)
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			a, b = ra, rb
			continue
		}
		if ca != cb {
			return ca < cb
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func splitNum(s string) (string, string) {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	n := s[:i]
	for len(n) > 1 && n[0] == '0' {
		n = n[1:]
	}
	return n, s[i:]
}

// remoteIP is the peer's address. Behind the FlyButter gateway the server
// listens on a Unix socket and the center passes the client in X-Real-IP.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.Header.Get("X-Real-IP")
}
