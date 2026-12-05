// Package relay is the wall's STUN/TURN server for viewers outside the PCs'
// network (fly.lan). It runs in the plugin on the center's public
// ports (kernel contributes.ports): the first UDP port answers STUN and
// TURN, the TCP port TURN over TCP, and the other UDP ports are the relayed
// addresses handed out to allocations.
//
// Browsers and agents first try to connect directly with the addresses STUN
// tells them; only when that fails (strict NAT on mobile data, company
// networks) does the picture flow through here, so a relayed picture costs
// the center's bandwidth. Writes towards viewers are capped (CapKbps) and
// packets over the cap are dropped, which the agents read as packet loss
// and answer with a lower bitrate.
package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // TURN REST credentials are HMAC-SHA1 by definition
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// Realm is the TURN realm.
const Realm = "flylan"

type Config struct {
	// UDPFirst..UDPLast: UDPFirst listens for STUN/TURN, the rest are relays.
	UDPFirst, UDPLast int
	// TCP is the TURN-over-TCP port (0 = none).
	TCP int
	// IP is the public address the internet reaches these ports at.
	IP net.IP
	// Secret signs the time-limited TURN credentials.
	Secret string
	// CapKbps returns the cap on relayed traffic towards viewers, all
	// allocations together (0 = no cap).
	CapKbps func() int
	// AllowPrivate lets the relay reach private addresses (tests and LAN
	// trials only: in production it would expose the center's networks).
	AllowPrivate bool
	Logf         func(string, ...any)
}

type Relay struct {
	cfg    Config
	server *turn.Server
	conns  []net.PacketConn
	ln     net.Listener
	bucket *bucket

	allocs    atomic.Int64
	lastAlloc atomic.Int64 // unix ms of the last allocation
	sent      atomic.Int64 // bytes towards clients since the last Stats
	dropped   atomic.Int64
	statMu    sync.Mutex
	statAt    time.Time
	lastKbps  int
	lastDrops int64
}

// Start opens the ports and serves until Close.
func Start(cfg Config) (*Relay, error) {
	if cfg.IP == nil || cfg.IP.To4() == nil {
		return nil, errors.New("relay needs a public IPv4 address")
	}
	if cfg.UDPFirst <= 0 || cfg.UDPLast <= cfg.UDPFirst {
		return nil, errors.New("relay needs at least two UDP ports")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.CapKbps == nil {
		cfg.CapKbps = func() int { return 0 }
	}
	r := &Relay{cfg: cfg, statAt: time.Now()}
	r.bucket = newBucket(cfg.CapKbps)

	udp, err := net.ListenPacket("udp4", "0.0.0.0:"+strconv.Itoa(cfg.UDPFirst))
	if err != nil {
		return nil, fmt.Errorf("relay UDP %d: %w", cfg.UDPFirst, err)
	}
	r.conns = append(r.conns, udp)
	gen := func() turn.RelayAddressGenerator {
		return &turn.RelayAddressGeneratorPortRange{
			RelayAddress: cfg.IP, Address: "0.0.0.0",
			MinPort: uint16(cfg.UDPFirst + 1), MaxPort: uint16(cfg.UDPLast),
			MaxRetries: 4 * (cfg.UDPLast - cfg.UDPFirst),
		}
	}
	sc := turn.ServerConfig{
		Realm:       Realm,
		AuthHandler: r.auth,
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn:            &capConn{PacketConn: udp, r: r},
			RelayAddressGenerator: gen(),
			PermissionHandler:     r.permit,
		}},
		LoggerFactory: loggerFactory(),
		EventHandler: turn.EventHandler{
			OnAllocationCreated: func(_, _ net.Addr, _, _, _ string, relayAddr net.Addr, _ int) {
				r.allocs.Add(1)
				r.lastAlloc.Store(time.Now().UnixMilli())
			},
			OnAllocationDeleted: func(_, _ net.Addr, _, _, _ string) { r.allocs.Add(-1) },
		},
	}
	if cfg.TCP > 0 {
		ln, err := net.Listen("tcp4", "0.0.0.0:"+strconv.Itoa(cfg.TCP))
		if err != nil {
			_ = udp.Close()
			return nil, fmt.Errorf("relay TCP %d: %w", cfg.TCP, err)
		}
		r.ln = ln
		sc.ListenerConfigs = []turn.ListenerConfig{{
			Listener:              &capListener{Listener: ln, r: r},
			RelayAddressGenerator: gen(),
			PermissionHandler:     r.permit,
		}}
	}
	s, err := turn.NewServer(sc)
	if err != nil {
		r.closePorts()
		return nil, err
	}
	r.server = s
	cfg.Logf("relay on %s: STUN/TURN udp %d, turn tcp %d, relays udp %d-%d", cfg.IP, cfg.UDPFirst, cfg.TCP, cfg.UDPFirst+1, cfg.UDPLast)
	return r, nil
}

func (r *Relay) closePorts() {
	for _, c := range r.conns {
		_ = c.Close()
	}
	if r.ln != nil {
		_ = r.ln.Close()
	}
}

// Close stops the server and frees the ports.
func (r *Relay) Close() {
	if r.server != nil {
		_ = r.server.Close()
	}
	r.closePorts()
}

// Credentials are TURN REST style: username "<expiry unix>:<who>", password
// base64(HMAC-SHA1(secret, username)).
func Credentials(secret, who string, ttl time.Duration) (user, pass string, expires int64) {
	expires = time.Now().Add(ttl).Unix()
	user = strconv.FormatInt(expires, 10) + ":" + who
	return user, sign(secret, user), expires
}

func sign(secret, user string) string {
	m := hmac.New(sha1.New, []byte(secret))
	m.Write([]byte(user))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func (r *Relay) auth(ra *turn.RequestAttributes) (string, []byte, bool) {
	exp, _, ok := strings.Cut(ra.Username, ":")
	if !ok {
		return "", nil, false
	}
	t, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || t < time.Now().Unix() {
		return "", nil, false
	}
	return ra.Username, turn.GenerateAuthKey(ra.Username, ra.Realm, sign(r.cfg.Secret, ra.Username)), true
}

// permit keeps the relay to the public internet: nobody may use it to reach
// the center's own networks (its database, other containers, the host).
func (r *Relay) permit(_ net.Addr, peer net.IP) bool {
	if r.cfg.AllowPrivate {
		return peer.To4() != nil
	}
	return PublicPeer(peer, r.cfg.IP)
}

var blocked = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/3"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// PublicPeer reports whether the relay may send to ip.
func PublicPeer(ip, self net.IP) bool {
	v4 := ip.To4()
	if v4 == nil || v4.Equal(self) {
		return false
	}
	for _, n := range blocked {
		if n.Contains(v4) {
			return false
		}
	}
	return true
}

// ICE servers for a wall page (STUN, TURN/UDP, TURN/TCP), valid for ttl.
func (r *Relay) ViewerConfig(who string, ttl time.Duration) *proto.Relay {
	user, pass, exp := Credentials(r.cfg.Secret, who, ttl)
	host := r.cfg.IP.String() + ":" + strconv.Itoa(r.cfg.UDPFirst)
	out := &proto.Relay{
		STUN:    proto.ICEServer{URLs: []string{"stun:" + host}},
		TURNUDP: proto.ICEServer{URLs: []string{"turn:" + host + "?transport=udp"}, Username: user, Credential: pass},
		Expires: exp,
	}
	if r.cfg.TCP > 0 {
		out.TURNTCP = proto.ICEServer{URLs: []string{"turn:" + r.cfg.IP.String() + ":" + strconv.Itoa(r.cfg.TCP) + "?transport=tcp"}, Username: user, Credential: pass}
	}
	return out
}

// AgentICE is what an agent needs to connect to an outside viewer: STUN
// only (its own address as the internet sees it). The viewer relays when
// needed; the agent's side of a relayed path is a plain UDP flow.
func (r *Relay) AgentICE() []proto.ICEServer {
	return []proto.ICEServer{{URLs: []string{"stun:" + r.cfg.IP.String() + ":" + strconv.Itoa(r.cfg.UDPFirst)}}}
}

// Stats is the relay's state for the console.
type Stats struct {
	IP          string `json:"ip"`
	UDP         string `json:"udp"`
	TCP         int    `json:"tcp,omitempty"`
	Allocations int64  `json:"allocations"`
	Kbps        int    `json:"kbps"`    // towards viewers, since the last call (≥ 1 s apart)
	Dropped     int64  `json:"dropped"` // packets over the cap in that time
	LastUsed    int64  `json:"lastUsed,omitempty"`
	CapKbps     int    `json:"capKbps"`
}

func (r *Relay) Stats() Stats {
	r.statMu.Lock()
	if d := time.Since(r.statAt); d >= time.Second {
		r.lastKbps = int(float64(r.sent.Swap(0)) * 8 / 1000 / d.Seconds())
		r.lastDrops = r.dropped.Swap(0)
		r.statAt = time.Now()
	}
	kbps, drops := r.lastKbps, r.lastDrops
	r.statMu.Unlock()
	return Stats{IP: r.cfg.IP.String(), UDP: strconv.Itoa(r.cfg.UDPFirst) + "-" + strconv.Itoa(r.cfg.UDPLast), TCP: r.cfg.TCP,
		Allocations: r.allocs.Load(), Kbps: kbps, Dropped: drops, LastUsed: r.lastAlloc.Load(), CapKbps: r.cfg.CapKbps()}
}

// ---------- the cap ----------

// bucket is a token bucket over bytes towards viewers. Small packets (STUN
// consent checks, RTCP, data channel acks) always pass: losing them would
// drop the connection instead of slowing the picture down.
type bucket struct {
	mu     sync.Mutex
	capKbp func() int
	tokens float64
	at     time.Time
}

const smallPacket = 300

func newBucket(capKbps func() int) *bucket {
	return &bucket{capKbp: capKbps, at: time.Now(), tokens: -1}
}

// take reports whether n bytes may go out now; wait makes TCP writers
// sleep for their turn instead of dropping (a stream cannot lose bytes).
func (b *bucket) take(n int, wait bool) bool {
	for {
		kbps := b.capKbp()
		if kbps <= 0 || n <= smallPacket {
			return true
		}
		rate := float64(kbps) * 1000 / 8 // bytes per second
		// A second's worth: video comes in bursts (a keyframe is many
		// packets at once) and a real bottleneck queues those, it does not
		// drop them. Only a sustained excess gets dropped.
		burst := rate
		if burst < 48<<10 {
			burst = 48 << 10
		}
		b.mu.Lock()
		now := time.Now()
		if b.tokens < 0 { // starts full
			b.tokens = burst
		}
		b.tokens += now.Sub(b.at).Seconds() * rate
		b.at = now
		if b.tokens > burst {
			b.tokens = burst
		}
		if b.tokens >= float64(n) {
			b.tokens -= float64(n)
			b.mu.Unlock()
			return true
		}
		need := (float64(n) - b.tokens) / rate
		b.mu.Unlock()
		if !wait {
			return false
		}
		time.Sleep(time.Duration(need * float64(time.Second)))
	}
}

// capConn is the UDP listener: what goes back to clients (viewers) is
// counted and capped.
type capConn struct {
	net.PacketConn
	r *Relay
}

func (c *capConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if !c.r.bucket.take(len(p), false) {
		c.r.dropped.Add(1)
		return len(p), nil
	}
	c.r.sent.Add(int64(len(p)))
	return c.PacketConn.WriteTo(p, addr)
}

type capListener struct {
	net.Listener
	r *Relay
}

func (l *capListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &capTCP{Conn: c, r: l.r}, nil
}

type capTCP struct {
	net.Conn
	r *Relay
}

func (c *capTCP) Write(p []byte) (int, error) {
	c.r.bucket.take(len(p), true)
	c.r.sent.Add(int64(len(p)))
	return c.Conn.Write(p)
}

// ---------- public address ----------

// ResolveIPv4 turns the center's public host into the IPv4 address the
// relay advertises.
func ResolveIPv4(ctx context.Context, host string) (net.IP, error) {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return nil, errors.New("no public host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return nil, errors.New("the relay needs an IPv4 address")
		}
		return ip.To4(), nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%s has no IPv4 address", host)
	}
	return ips[0].To4(), nil
}

// loggerFactory is quiet unless FLYLAN_RELAY_DEBUG=1.
func loggerFactory() logging.LoggerFactory {
	if os.Getenv("FLYLAN_RELAY_DEBUG") == "1" {
		f := logging.NewDefaultLoggerFactory()
		f.DefaultLogLevel = logging.LogLevelDebug
		return f
	}
	return quietLogs{}
}

// quietLogs keeps pion's TURN logging out of the plugin log.
type quietLogs struct{}

func (quietLogs) NewLogger(string) logging.LeveledLogger { return quietLogger{} }

type quietLogger struct{}

func (quietLogger) Trace(string)          {}
func (quietLogger) Tracef(string, ...any) {}
func (quietLogger) Debug(string)          {}
func (quietLogger) Debugf(string, ...any) {}
func (quietLogger) Info(string)           {}
func (quietLogger) Infof(string, ...any)  {}
func (quietLogger) Warn(string)           {}
func (quietLogger) Warnf(string, ...any)  {}
func (quietLogger) Error(string)          {}
func (quietLogger) Errorf(string, ...any) {}
