// Package proto holds the JSON messages exchanged over the signalling
// WebSockets. Video never travels here: browsers and agents talk WebRTC
// directly, the server only passes offers and answers along.
package proto

import "encoding/json"

// Message is the envelope for every signalling message. Unused fields are
// omitted, so each type only carries what it needs.
type Message struct {
	Type    string      `json:"type"`
	Session string      `json:"session,omitempty"`
	Agent   string      `json:"agent,omitempty"`
	SDP     string      `json:"sdp,omitempty"`
	Error   string      `json:"error,omitempty"`
	Hello   *AgentInfo  `json:"hello,omitempty"`
	Agents  []AgentView `json:"agents,omitempty"`
	// Control marks an offer whose viewer may use keyboard and mouse
	// (server → agent), and tells a wall page it may (welcome).
	Control bool   `json:"control,omitempty"`
	Version string `json:"version,omitempty"` // update: the agent version to fetch
	// Peers (update, server → agent): LAN addresses (host:port) of agents
	// already on that version; the big files are fetched from them first.
	Peers []string `json:"peers,omitempty"`
	// Status (update, agent → server): progress, e.g. "下载中 45%（局域网）".
	Status string `json:"status,omitempty"`
	// Mode (offer) is "wan" when the viewer watches from outside the PC's
	// network (0.7.0): the agent then streams the thrifty outside profiles
	// and gathers public candidates with the ICE servers in ICE.
	Mode string      `json:"mode,omitempty"`
	ICE  []ICEServer `json:"ice,omitempty"`
	// You (welcome) is the wall page's own address as the center sees it;
	// the page compares it with each PC's Addr to tell LAN from outside.
	You string `json:"you,omitempty"`
	// Relay (welcome, relay) is how a wall page reaches the center's
	// STUN/TURN relay; absent when the center has no public ports for it.
	Relay *Relay `json:"relay,omitempty"`
	// Quality (quality; also in welcome) is the wall's 画质 settings
	// (0.8.0): server → agent and viewer after every change, viewer →
	// server to save new ones (control links only; Error set on refusal).
	Quality *Quality `json:"quality,omitempty"`
	// QualityPCs (welcome and quality, server → viewer; 0.9.0) holds the
	// single-PC settings by agent id. A viewer saves one PC's settings by
	// sending quality with Agent set; an empty Quality drops them.
	QualityPCs map[string]Quality `json:"qualityPcs,omitempty"`
	// Snap (snap, server ↔ agent; 1.1.0) asks an agent for one still JPEG
	// frame (for the state recognition service) and carries the reply back.
	Snap *Snap `json:"snap,omitempty"`
	// ExecReq / ExecResp (exec, server ↔ agent; 1.2.2) carry thin automation
	// primitives for sibling plugins (e.g. flow.script), correlated by Session.
	ExecReq  *ExecReq  `json:"execReq,omitempty"`
	ExecResp *ExecResp `json:"execResp,omitempty"`
}

// ExecReq asks an agent to perform one atomic desktop/system primitive.
type ExecReq struct {
	Action string          `json:"action"`
	Params json.RawMessage `json:"params,omitempty"`
}

// ExecResp returns the JSON result or error for one ExecReq.
type ExecResp struct {
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

// Snap carries a still-frame request (server → agent) or reply (agent →
// server), correlated by Message.Session.
type Snap struct {
	Width   int    `json:"w,omitempty"`       // request: max width (default 960); reply: actual width
	Height  int    `json:"h,omitempty"`       // reply: actual height
	Quality int    `json:"q,omitempty"`       // request: JPEG quality 30..95 (default 75)
	JPEG    string `json:"jpeg,omitempty"`    // reply: base64-encoded JPEG
	Desktop string `json:"desktop,omitempty"` // Windows input desktop (Default / Winlogon / Screen-saver)
	Window  string `json:"window,omitempty"`  // foreground window title (best-effort)
}

// PCState is the recognised target state reported by an external inference
// service and shown as a badge on the wall card and console PC list (1.1.0).
type PCState struct {
	Label      string  `json:"label"`                // short state name shown on the badge
	Tone       string  `json:"tone,omitempty"`       // good | info | warn | bad | muted
	Detail     string  `json:"detail,omitempty"`     // extra context shown in tooltips
	Rule       string  `json:"rule,omitempty"`       // matched rule name/id
	Confidence float64 `json:"confidence,omitempty"` // 0..1 optional confidence
	Since      int64   `json:"since,omitempty"`      // unix ms when this label started
	UpdatedAt  int64   `json:"updatedAt,omitempty"`  // unix ms of the latest report
}

// NormalizeTone keeps only known badge tones, defaulting to "muted".
func NormalizeTone(s string) string {
	switch s {
	case "good", "info", "warn", "bad", "muted":
		return s
	default:
		return "muted"
	}
}

// ProfileSpec is one picture quality: maximum width (never upscaled),
// frame rate and bitrate.
type ProfileSpec struct {
	Width int `json:"w"`
	FPS   int `json:"fps"`
	Kbps  int `json:"kbps"`
}

// Quality holds the four pictures an agent can send; a nil entry keeps the
// agent's own default (its command-line flag, DefaultQuality unless set).
type Quality struct {
	Low     *ProfileSpec `json:"low,omitempty"`     // 局域网 · 墙上
	High    *ProfileSpec `json:"high,omitempty"`    // 局域网 · 点开（控制也用它）
	WANLow  *ProfileSpec `json:"wanLow,omitempty"`  // 外网 · 墙上
	WANHigh *ProfileSpec `json:"wanHigh,omitempty"` // 外网 · 点开
}

// DefaultQuality is what agents send without settings.
func DefaultQuality() Quality {
	return Quality{
		Low:     &ProfileSpec{Width: 960, FPS: 30, Kbps: 2000},
		High:    &ProfileSpec{Width: 1920, FPS: 60, Kbps: 8000},
		WANLow:  &ProfileSpec{Width: 640, FPS: 15, Kbps: 400},
		WANHigh: &ProfileSpec{Width: 1920, FPS: 30, Kbps: 4000},
	}
}

// Limits of a ProfileSpec.
const (
	MinWidth, MaxWidth = 320, 3840
	MinFPS, MaxFPS     = 5, 60
	MinKbps, MaxKbps   = 100, 50000
)

// Valid reports whether p is inside the limits. A zero field is not set
// (single-PC settings: that field follows the settings for all PCs).
func (p *ProfileSpec) Valid() bool {
	return p == nil || (p.Width == 0 || p.Width >= MinWidth && p.Width <= MaxWidth && p.Width%2 == 0) &&
		(p.FPS == 0 || p.FPS >= MinFPS && p.FPS <= MaxFPS) && (p.Kbps == 0 || p.Kbps >= MinKbps && p.Kbps <= MaxKbps)
}

func (p *ProfileSpec) empty() bool { return p == nil || *p == ProfileSpec{} }

// Valid reports whether every set entry is inside the limits.
func (q *Quality) Valid() bool {
	return q != nil && q.Low.Valid() && q.High.Valid() && q.WANLow.Valid() && q.WANHigh.Valid()
}

func (q *Quality) entries() []**ProfileSpec {
	return []**ProfileSpec{&q.Low, &q.High, &q.WANLow, &q.WANHigh}
}

// Clean drops entries with no field set; it reports whether any is left.
func (q *Quality) Clean() bool {
	left := false
	for _, e := range q.entries() {
		if (*e).empty() {
			*e = nil
		} else {
			left = true
		}
	}
	return left
}

// Resolve is what one PC runs: the settings for all PCs with that PC's own
// fields on top, missing fields filled from DefaultQuality. An entry set in
// neither stays nil (the agent keeps its own default).
func Resolve(all, pc Quality) Quality {
	def := DefaultQuality()
	var out Quality
	oe, ae, pe, de := out.entries(), all.entries(), pc.entries(), def.entries()
	for i := range oe {
		a, p := *ae[i], *pe[i]
		if a.empty() && p.empty() {
			continue
		}
		r := **de[i]
		for _, src := range []*ProfileSpec{a, p} {
			if src == nil {
				continue
			}
			if src.Width > 0 {
				r.Width = src.Width
			}
			if src.FPS > 0 {
				r.FPS = src.FPS
			}
			if src.Kbps > 0 {
				r.Kbps = src.Kbps
			}
		}
		*oe[i] = &r
	}
	return out
}

// ICEServer is one STUN or TURN server, as RTCIceServer takes it.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Relay is the center's STUN/TURN relay as a wall page uses it: STUN for
// direct connections through NAT, TURN over UDP, then TURN over TCP when
// a direct path cannot be found. Credentials expire (Expires, unix s); the
// server sends fresh ones before that.
type Relay struct {
	STUN    ICEServer `json:"stun"`
	TURNUDP ICEServer `json:"turnUdp"`
	TURNTCP ICEServer `json:"turnTcp,omitempty"`
	Expires int64     `json:"expires"`
}

// Message types.
const (
	TypeHello  = "hello"  // agent → server, first message
	TypeOffer  = "offer"  // viewer → server → agent
	TypeAnswer = "answer" // agent → server → viewer
	TypeClose  = "close"  // either side: the session is over
	TypeError  = "error"  // agent → server → viewer: the offer failed
	TypeAgents = "agents" // server → viewer: the full agent list
	TypeForget = "forget" // viewer → server: drop an offline agent from the wall
	// TypeWelcome is the first message to a wall page: what its link allows.
	TypeWelcome = "welcome"
	// TypeUpdate asks an agent to update itself (server → agent); an agent
	// answers with it only to report a failed update (Error set).
	TypeUpdate = "update"
	// TypeRelay carries fresh relay credentials to a wall page (server →
	// viewer), before the old ones expire.
	TypeRelay = "relay"
	// TypeQuality carries the wall's 画质 settings (0.8.0), see Message.Quality.
	TypeQuality = "quality"
	// TypeSnap asks an agent for a single still JPEG frame and returns it (1.1.0).
	TypeSnap = "snap"
	// TypeExec carries one automation primitive request/reply (1.2.2).
	TypeExec = "exec"
)

// AgentInfo is what an agent says about itself when it connects.
type AgentInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OS      string `json:"os"`
	Version string `json:"version"`
	Encoder string `json:"encoder"`
	Source  string `json:"source"`
	// Control is true when the agent accepts keyboard and mouse input
	// (0.3.0 and later, unless switched off on that PC).
	Control bool `json:"control,omitempty"`
	// Files is true when the agent takes dropped files (0.4.0 and later,
	// same switch as Control).
	Files bool `json:"files,omitempty"`
	// LAN lists host:port where this agent hands its own files to other
	// agents updating over the LAN (0.4.1 and later).
	LAN []string `json:"lan,omitempty"`
	// Mode is how a Windows agent runs (0.6.0 and later): "service" — the
	// FlyLanAgent service, online before logon and on the lock screen
	// and UAC — or "task", the logon task (no admin rights to install it).
	Mode string `json:"mode,omitempty"`
	// UpdateError is the last failed self-update, kept by the server.
	UpdateError string `json:"updateError,omitempty"`
	// UpdateStatus is what an update is doing right now (server side).
	UpdateStatus string `json:"updateStatus,omitempty"`
}

// AgentView is one tile on the wall: a known agent, online or not.
type AgentView struct {
	AgentInfo
	Alias    string   `json:"alias,omitempty"` // name set in the console, shown instead of Name
	Online   bool     `json:"online"`
	Addr     string   `json:"addr,omitempty"`
	LastSeen int64    `json:"lastSeen"`        // unix ms
	State    *PCState `json:"state,omitempty"` // latest recognised state (1.1.0)
}

// Control is sent over the WebRTC data channel "ctl", browser → agent.
// Input fields are honoured only on sessions the server marked Control.
type Control struct {
	Quality string `json:"q,omitempty"` // "low" | "high" | "ctl" (high without the pointer, control only)
	// Input: "m" move to X,Y (0..1 of the picture), "r" relative move DX,DY,
	// "b" mouse button B (0 left, 1 middle, 2 right, 3 back, 4 forward)
	// down/up by D, "w" wheel DX,DY (120 per notch, DY > 0 scrolls up),
	// "k" key Code (KeyboardEvent.code) down/up by D, "x" release all,
	// "lock" lock the PC (Win+L), "sas" Ctrl+Alt+Del (0.6.1 and later),
	// "clip" put Text on the PC's clipboard (0.6.2; the page sends it on
	// Ctrl+V, just before the V), "combo" press the shortcut Keys (0.13.0).
	Input string  `json:"i,omitempty"`
	X     float64 `json:"x,omitempty"`
	Y     float64 `json:"y,omitempty"`
	DX    int     `json:"dx,omitempty"`
	DY    int     `json:"dy,omitempty"`
	B     int     `json:"b,omitempty"`
	D     bool    `json:"d,omitempty"`
	Code  string  `json:"c,omitempty"`
	// VK (0.13.0): send key Code by its virtual key as well as its scan
	// code. Windows hotkeys (Alt+Tab, Win+D, Ctrl+Shift+Esc) go by virtual
	// key; typing keeps the scan-code-only path games expect.
	VK bool `json:"vk,omitempty"`
	// Keys (0.13.0, Input "combo"): a shortcut pressed in order and let go
	// in reverse, in one go, by virtual key. Failures come back as
	// {"t":"err","text":...} on the same channel.
	Keys []string `json:"keys,omitempty"`
	Text string   `json:"text,omitempty"`
	// Net "slow": an outside viewer's picture is piling up (its jitter
	// buffer keeps growing), the agent treats it like packet loss (0.7.0).
	Net string `json:"net,omitempty"`
}

// InputErr tells a controlling page that a shortcut did not reach the PC
// (0.13.0).
type InputErr struct {
	Type string `json:"t"` // "err"
	Text string `json:"text"`
}

// Clip is the PC's clipboard text, sent to controlling pages when it
// changes there (0.6.2), so copying on the PC copies on the viewer's side.
type Clip struct {
	Type string `json:"t"` // "clip"
	Text string `json:"text"`
}

// Stat is sent over the data channel once a second, agent → browser.
type Stat struct {
	Type    string `json:"t"` // "stat"
	Quality string `json:"q"`
	FPS     int    `json:"fps"`
	Encoder string `json:"enc"`
	Source  string `json:"src"`
	Width   int    `json:"w"`
	Height  int    `json:"h"`
	// Lag is how long frames waited for the encoder in the last second
	// (ms, on top of encoding one frame). Reduced means this PC could
	// not keep up with the configured quality and the agent stepped it
	// down by itself; MaxFPS/MaxWidth are what it is now capped to.
	Lag      int  `json:"lag"`
	Reduced  bool `json:"down,omitempty"`
	MaxFPS   int  `json:"mfps,omitempty"`
	MaxWidth int  `json:"mw,omitempty"`
	// Outside viewers (0.7.0): WAN is set on the thrifty outside profiles;
	// NetDown says the network, not the encoder, holds it down, and Kbps is
	// the bitrate in use.
	WAN     bool `json:"wan,omitempty"`
	NetDown bool `json:"ndown,omitempty"`
	Kbps    int  `json:"kbps,omitempty"`
}

// Display is the name shown on the wall.
func (v AgentView) Display() string {
	if v.Alias != "" {
		return v.Alias
	}
	return v.Name
}

// Cursor tells a controlling page which pointer the PC shows, so the page
// can draw it locally with no video delay. PNG (base64) and the hot spot
// come the first time a shape is used; later only its key.
type Cursor struct {
	Type string `json:"t"` // "cur"
	Key  string `json:"k,omitempty"`
	PNG  string `json:"png,omitempty"`
	X    int    `json:"x,omitempty"`
	Y    int    `json:"y,omitempty"`
	Hide bool   `json:"hide,omitempty"` // the PC hides the pointer (games)
}
