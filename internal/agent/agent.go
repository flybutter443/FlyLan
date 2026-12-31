// Package agent is the program that runs on each watched Windows PC. It keeps
// a signalling WebSocket open to the server and answers WebRTC offers from
// wall pages; video then flows straight from this PC to the browser.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"

	"github.com/flybutter443/FlyLan/internal/proto"
)

type Config struct {
	Server  string // http(s)://host:port of the wall server
	Token   string
	ID      string
	Name    string
	FFmpeg  string
	Encoder string   // empty = probe
	Sources []string // empty = platform default
	UDPPort int      // 0 = random ports per connection
	Low     Profile
	High    Profile
	// WANLow and WANHigh are the outside profiles (0.7.0): what a viewer
	// outside the PC's network gets, thriftier and adapted to the network.
	// Zero values take DefaultWANLow / DefaultWANHigh.
	WANLow  Profile
	WANHigh Profile
	// NoControl refuses keyboard and mouse from every wall page.
	NoControl bool
	// PeerPort serves this agent's files to other agents updating over the
	// LAN (TCP); 0 turns it off.
	PeerPort int
	// Mode is how the agent runs on Windows: "service" (the FlyLanAgent
	// service, also on the login and lock screens) or "task" (after logon).
	Mode string
	Logf func(string, ...any)
}

type Agent struct {
	cfg     Config
	logf    func(string, ...any)
	ffmpeg  string
	encoder string
	sources []string
	api     *webrtc.API
	low     *Stream
	high    *Stream
	ctl     *Stream // high quality without the pointer, for controlling pages
	// The same three for viewers outside the PC's network (0.7.0).
	wlow, whigh, wctl *Stream
	cursors           *cursorCache
	// dropTarget picks the folder for a file drop (platform specific).
	dropTarget dropTarget
	input      injector // nil when control is off or unsupported
	lan        []string // host:port of the LAN update server

	mu     sync.Mutex
	source string
	peers  map[string]*peer
	send   chan proto.Message

	updating     bool
	updateFailAt time.Time
	updateErr    string
	snapMu       sync.Mutex

	ffEncMu    sync.Mutex
	ffEnc      string // lazily probed ffmpeg encoder when runtime falls back from native
	nativeMu   sync.Mutex
	native     *nativeHub
	nativeRefs int
}

// Outside profiles: wall tiles about 0.4 Mbps each, the enlarged PC up to
// about 4 Mbps; both step down further when the network asks for it.
var (
	DefaultWANLow  = Profile{Name: "wan-low", Width: 640, FPS: 15, Kbps: 400}
	DefaultWANHigh = Profile{Name: "wan-high", Width: 1920, FPS: 30, Kbps: 4000}
)

type peer struct {
	pc      *webrtc.PeerConnection
	sub     *Sub
	wan     bool          // an outside viewer (0.7.0)
	control bool          // the server marked this viewer's link as allowed to control
	input   *inputSession // set once the viewer sent input
	lastIn  time.Time
	ctl     *webrtc.DataChannel // the page's "ctl" channel, for replies
}

func New(ctx context.Context, cfg Config) (*Agent, error) {
	a := &Agent{cfg: cfg, logf: cfg.Logf, peers: map[string]*peer{}}
	if a.logf == nil {
		a.logf = func(string, ...any) {}
	}
	ff, ffErr := FindFFmpeg(cfg.FFmpeg)
	a.ffmpeg = ff
	a.encoder = cfg.Encoder
	if a.encoder == "" && wantsNativeSource(cfg.Sources) {
		if ne := probeNative(ctx, a.logf); ne != "" {
			a.encoder = ne
		}
	} else if a.encoder == "native" || isNativeEncoder(a.encoder) {
		if ne := probeNative(ctx, a.logf); ne != "" {
			if a.encoder == "native" || a.encoder == ne {
				a.encoder = ne
			}
		} else {
			a.encoder = ""
		}
	}
	if a.encoder == "" {
		if ffErr != nil {
			return nil, fmt.Errorf("native hardware encoder unavailable and ffmpeg not found: %w", ffErr)
		}
		a.encoder = ProbeEncoder(ctx, ff, a.logf)
	} else if !isNativeEncoder(a.encoder) && ffErr != nil {
		return nil, fmt.Errorf("ffmpeg not found (put ffmpeg next to the agent): %w", ffErr)
	}
	a.sources = cfg.Sources
	if len(a.sources) == 0 {
		a.sources = defaultSourcesFor(a.encoder)
		if a.ffmpeg == "" && isNativeEncoder(a.encoder) {
			a.sources = []string{nativeSource}
		}
	}
	a.logf("encoder %s, sources %v (ffmpeg %s)", a.encoder, a.sources, ff)

	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly) // resolve the browser's .local candidates
	se.SetInterfaceFilter(keepInterface)
	if cfg.UDPPort > 0 {
		mux, err := ice.NewMultiUDPMuxFromPort(cfg.UDPPort,
			ice.UDPMuxFromPortWithInterfaceFilter(keepInterface),
			ice.UDPMuxFromPortWithNetworks(ice.NetworkTypeUDP4))
		if err != nil {
			// Not fatal: the firewall rule is per program, so random ports work too.
			a.logf("udp port %d unavailable (%v), using random ports", cfg.UDPPort, err)
		} else {
			se.SetICEUDPMux(mux)
		}
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	a.api = webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir))
	a.low = newStream(a, cfg.Low)
	a.high = newStream(a, cfg.High)
	ctl := cfg.High
	ctl.Name, ctl.NoMouse = "ctl", true
	a.ctl = newStream(a, ctl)
	wl, wh := a.wanBase(cfg.WANLow, DefaultWANLow), a.wanBase(cfg.WANHigh, DefaultWANHigh)
	wl.Name, wh.Name = "wan-low", "wan-high"
	wc := wh
	wc.Name, wc.NoMouse = "wan-ctl", true
	a.wlow, a.whigh, a.wctl = newWANStream(a, wl), newWANStream(a, wh), newWANStream(a, wc)
	a.cursors = newCursorCache()
	a.dropTarget = platformDropTarget
	a.startPeerServer(cfg.PeerPort)
	if inputSupported && !cfg.NoControl {
		a.input = newInjector()
	}
	return a, nil
}

// keepInterface skips virtual adapters that browsers on the LAN cannot reach.
func keepInterface(name string) bool {
	n := strings.ToLower(name)
	for _, bad := range []string{"docker", "veth", "br-", "vethernet", "virtualbox", "vmware", "loopback", "tailscale", "zerotier"} {
		if strings.Contains(n, bad) {
			return false
		}
	}
	return true
}

func (a *Agent) setSource(s string) {
	a.mu.Lock()
	a.source = s
	a.mu.Unlock()
}

func (a *Agent) currentSource() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.source == "" && len(a.sources) > 0 {
		return a.sources[0]
	}
	return a.source
}

// ffmpegEncoder resolves an ffmpeg encoder name for fallback sources.
func (a *Agent) ffmpegEncoder() (string, error) {
	if !isNativeEncoder(a.encoder) {
		return a.encoder, nil
	}
	if a.ffmpeg == "" {
		return "", errors.New("ffmpeg unavailable for fallback")
	}
	a.ffEncMu.Lock()
	defer a.ffEncMu.Unlock()
	if a.ffEnc == "" {
		a.ffEnc = ProbeEncoder(context.Background(), a.ffmpeg, a.logf)
	}
	return a.ffEnc, nil
}

func (a *Agent) activeEncoder() string {
	if isNativeEncoder(a.encoder) && a.currentSource() != nativeSource {
		a.ffEncMu.Lock()
		fe := a.ffEnc
		a.ffEncMu.Unlock()
		if fe != "" {
			return fe
		}
	}
	return a.encoder
}

// Run keeps the signalling connection up until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		a.logf("server connection lost: %v (retry in %s)", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
	a.closeAll()
	return ctx.Err()
}

func (a *Agent) wsURL() (string, error) {
	u, err := url.Parse(a.cfg.Server)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/agent"
	q := u.Query()
	q.Set("token", a.cfg.Token)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (a *Agent) session(ctx context.Context) error {
	wsu, err := a.wsURL()
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	c, _, err := websocket.Dial(dctx, wsu, nil)
	cancel()
	if err != nil {
		return err
	}
	c.SetReadLimit(4 << 20)
	defer c.CloseNow()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	send := make(chan proto.Message, 32)
	a.mu.Lock()
	a.send = send
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.send == send {
			a.send = nil
		}
		a.mu.Unlock()
	}()

	hello := proto.Message{Type: proto.TypeHello, Hello: &proto.AgentInfo{
		ID: a.cfg.ID, Name: a.cfg.Name, OS: runtime.GOOS, Version: Version,
		Encoder: a.encoder, Source: a.currentSource(), Control: a.input != nil, Files: a.input != nil,
		LAN: a.lan, Mode: a.cfg.Mode,
	}}
	if err := wsjson.Write(ctx, c, hello); err != nil {
		return err
	}
	a.logf("connected to %s as %s (%s)", a.cfg.Server, a.cfg.Name, a.cfg.ID)

	errc := make(chan error, 2)
	go func() {
		ping := time.NewTicker(15 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-ctx.Done():
				errc <- ctx.Err()
				return
			case m := <-send:
				if err := wsjson.Write(ctx, c, m); err != nil {
					errc <- err
					return
				}
			case <-ping.C:
				pctx, pc := context.WithTimeout(ctx, 10*time.Second)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					errc <- fmt.Errorf("ping: %w", err)
					return
				}
			}
		}
	}()
	go func() {
		for {
			var m proto.Message
			if err := wsjson.Read(ctx, c, &m); err != nil {
				errc <- err
				return
			}
			a.handle(m)
		}
	}()
	return <-errc
}

func (a *Agent) post(m proto.Message) {
	a.mu.Lock()
	send := a.send
	a.mu.Unlock()
	if send == nil {
		return
	}
	select {
	case send <- m:
	default:
	}
}

func (a *Agent) handle(m proto.Message) {
	switch m.Type {
	case proto.TypeOffer:
		go func() {
			sdp, err := a.answer(m.Session, m.SDP, m.Control, m.Mode == "wan", m.ICE)
			if err != nil {
				a.logf("session %s: %v", m.Session, err)
				a.post(proto.Message{Type: proto.TypeError, Session: m.Session, Error: err.Error()})
				return
			}
			a.post(proto.Message{Type: proto.TypeAnswer, Session: m.Session, SDP: sdp})
		}()
	case proto.TypeClose:
		a.closePeer(m.Session)
	case proto.TypeUpdate:
		a.requestUpdate(m.Version, m.Peers)
	case proto.TypeQuality:
		if m.Quality != nil {
			a.applyQuality(*m.Quality)
		}
	case proto.TypeSnap:
		go a.handleSnap(m.Session, m.Snap)
	case proto.TypeExec:
		go a.handleExec(m.Session, m.ExecReq)
	}
}

// applyQuality takes the wall's 画质 settings (0.8.0): each set entry
// replaces this agent's own default (its flag) for that picture.
func (a *Agent) applyQuality(q proto.Quality) {
	if !q.Valid() {
		return
	}
	pick := func(base Profile, p *proto.ProfileSpec) Profile {
		if p != nil {
			if p.Width > 0 {
				base.Width = p.Width
			}
			if p.FPS > 0 {
				base.FPS = p.FPS
			}
			if p.Kbps > 0 {
				base.Kbps = p.Kbps
			}
		}
		return base
	}
	low, high := pick(a.cfg.Low, q.Low), pick(a.cfg.High, q.High)
	wl, wh := pick(a.wanBase(a.cfg.WANLow, DefaultWANLow), q.WANLow), pick(a.wanBase(a.cfg.WANHigh, DefaultWANHigh), q.WANHigh)
	changed := false
	for _, c := range []struct {
		s *Stream
		p Profile
	}{{a.low, low}, {a.high, high}, {a.ctl, high}, {a.wlow, wl}, {a.whigh, wh}, {a.wctl, wh}} {
		if c.s.setProfile(c.p) {
			changed = true
		}
	}
	if changed {
		a.logf("画质: 局域网 %s / %s, 外网 %s / %s", low, high, wl, wh)
	}
}

func (a *Agent) wanBase(p, def Profile) Profile {
	if p.Width == 0 {
		return def
	}
	return p
}

func protoUpdateError(msg string) proto.Message {
	return proto.Message{Type: proto.TypeUpdate, Error: msg}
}

// updateStatus tells the console what the update is doing.
func (a *Agent) updateStatus(s string) {
	a.post(proto.Message{Type: proto.TypeUpdate, Status: s})
}

// controlActive reports whether a viewer sent input within d.
func (a *Agent) controlActive(d time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.peers {
		if p.input != nil && time.Since(p.lastIn) < d {
			return true
		}
	}
	return false
}

// onInput applies one input message if this viewer may control the PC.
func (a *Agent) onInput(p *peer, c proto.Control) {
	if !p.control || a.input == nil {
		return
	}
	a.mu.Lock()
	if p.input == nil {
		p.input = newInputSession(a)
		if dc := p.ctl; dc != nil {
			p.input.reply = func(m any) {
				if b, err := json.Marshal(m); err == nil {
					_ = dc.SendText(string(b))
				}
			}
		}
		a.logf("remote control started")
	}
	p.lastIn = time.Now()
	in := p.input
	a.mu.Unlock()
	in.apply(c)
}

func (a *Agent) releaseInput(p *peer) {
	a.mu.Lock()
	in := p.input
	a.mu.Unlock()
	if in != nil {
		in.release()
	}
}

// streams returns the low, high and control streams for a viewer: the
// outside ones for a WAN viewer.
func (a *Agent) streams(wan bool) (low, high, ctl *Stream) {
	if wan {
		return a.wlow, a.whigh, a.wctl
	}
	return a.low, a.high, a.ctl
}

func (a *Agent) answer(session, offer string, control, wan bool, ice []proto.ICEServer) (string, error) {
	conf := webrtc.Configuration{}
	if wan {
		// STUN tells the agent its public address; an outside viewer that
		// cannot reach it directly relays through the center.
		for _, s := range ice {
			conf.ICEServers = append(conf.ICEServers, webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential})
		}
	}
	pc, err := a.api.NewPeerConnection(conf)
	if err != nil {
		return "", err
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}, "video", "screen")
	if err != nil {
		pc.Close()
		return "", err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		pc.Close()
		return "", err
	}
	sub := &Sub{track: track}
	p := &peer{pc: pc, sub: sub, control: control, wan: wan}
	go func() { // drain RTCP: handle PLI/FIR instant keyframes and outside loss reports
		buf := make([]byte, 1500)
		for {
			n, _, err := sender.Read(buf)
			if err != nil {
				return
			}
			loss, hasLoss, wantKey := parseRTCP(buf[:n])
			if wantKey {
				sub.requestKeyFrame()
			}
			if wan && hasLoss {
				sub.report(loss)
			}
		}
	}()
	low, high, ctlStream := a.streams(wan)

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() == "file" {
			// Files only from pages allowed to control this PC.
			if p.control && a.input != nil {
				a.acceptFiles(dc)
			} else {
				dc.OnOpen(func() { _ = dc.Close() })
			}
			return
		}
		if dc.Label() != "ctl" {
			return
		}
		done := make(chan struct{})
		a.mu.Lock()
		p.ctl = dc
		a.mu.Unlock()
		dc.OnOpen(func() {
			go a.statLoop(dc, sub, done)
			if p.control && a.input != nil {
				go a.cursorLoop(dc, sub, done)
				go a.clipLoop(dc, sub, done)
			}
		})
		dc.OnClose(func() { close(done); a.releaseInput(p) })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			var c proto.Control
			if json.Unmarshal(msg.Data, &c) != nil {
				return
			}
			if c.Input != "" {
				// Slow or multi-step actions (lock helper, SAS pipe, shortcut hold)
				// run off pion's DataChannel callback so mouse/key traffic never stalls.
				switch c.Input {
				case "combo", "lock", "sas":
					go a.onInput(p, c)
				default:
					a.onInput(p, c)
				}
				return
			}
			if c.Net == "slow" && p.wan {
				sub.report(netLossBad) // the page's picture is piling up
				return
			}
			switch c.Quality {
			case "ctl":
				if p.control && a.input != nil {
					ctlStream.Switch(sub)
				} else {
					high.Switch(sub)
				}
			case "high":
				high.Switch(sub)
			case "low":
				low.Switch(sub)
			case "off": // nobody looks at this picture right now (0.11.0)
				sub.Pause()
			}
		})
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			// Start on the wall quality; an ICE restart must not undo a
			// viewer's switch to high.
			sub.mu.Lock()
			first := sub.want == nil && !sub.paused
			sub.mu.Unlock()
			if first {
				low.Switch(sub)
			}
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			a.closePeer(session)
		}
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		pc.Close()
		return "", err
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		pc.Close()
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(ans); err != nil {
		pc.Close()
		return "", err
	}
	select {
	case <-gathered:
	case <-time.After(3 * time.Second):
	}
	a.mu.Lock()
	old := a.peers[session]
	a.peers[session] = p
	a.mu.Unlock()
	if old != nil {
		go a.closeP(old)
	}
	ld := pc.LocalDescription()
	if ld == nil {
		return "", errors.New("no local description")
	}
	return ld.SDP, nil
}

func (a *Agent) statLoop(dc *webrtc.DataChannel, sub *Sub, done chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		sub.mu.Lock()
		q := "low"
		switch sub.cur {
		case a.high, a.whigh:
			q = "high"
		case a.ctl, a.wctl:
			q = "ctl"
		}
		if sub.paused {
			q = "off"
		}
		cur := sub.cur
		w, h := sub.w, sub.h
		sub.mu.Unlock()
		st := proto.Stat{Type: "stat", Quality: q, FPS: int(sub.frames.Swap(0)),
			Encoder: a.activeEncoder(), Source: a.currentSource(), Width: w, Height: h}
		if cur != nil {
			p, lag, reduced, netDown := cur.Quality()
			st.Lag, st.Reduced, st.NetDown = lag, reduced, netDown
			if reduced || netDown {
				st.MaxFPS, st.MaxWidth = p.FPS, p.Width
			}
			if cur.WAN() {
				st.WAN, st.Kbps = true, p.Kbps
			}
		}
		b, _ := json.Marshal(st)
		if dc.SendText(string(b)) != nil {
			return
		}
	}
}

func (a *Agent) closeP(p *peer) {
	a.releaseInput(p)
	p.sub.Close()
	_ = p.pc.Close()
}

func (a *Agent) closePeer(session string) {
	a.mu.Lock()
	p := a.peers[session]
	delete(a.peers, session)
	a.mu.Unlock()
	if p != nil {
		a.closeP(p)
	}
}

func (a *Agent) closeAll() {
	a.mu.Lock()
	peers := a.peers
	a.peers = map[string]*peer{}
	a.mu.Unlock()
	for _, p := range peers {
		a.closeP(p)
	}
	a.closeNative()
}
