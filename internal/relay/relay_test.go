package relay

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pion/turn/v5"
)

func TestPublicPeer(t *testing.T) {
	self := net.ParseIP("47.1.2.3")
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "112.10.20.30": true,
		"47.1.2.3": false, "127.0.0.1": false, "10.1.2.3": false, "172.17.0.2": false, "192.168.1.5": false,
		"169.254.1.1": false, "100.64.1.1": false, "0.0.0.0": false, "224.0.0.1": false, "::1": false,
	} {
		if got := PublicPeer(net.ParseIP(ip), self); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}

func TestCredentials(t *testing.T) {
	r := &Relay{cfg: Config{Secret: "s3cret"}}
	user, pass, exp := Credentials("s3cret", "viewer", time.Hour)
	if !strings.HasSuffix(user, ":viewer") || exp < time.Now().Unix() {
		t.Fatal(user, exp)
	}
	_, key, ok := r.auth(&turn.RequestAttributes{Username: user, Realm: Realm})
	if !ok || string(key) != string(turn.GenerateAuthKey(user, Realm, pass)) {
		t.Fatal("good credentials refused")
	}
	old, _, _ := Credentials("s3cret", "viewer", -time.Minute)
	if _, _, ok := r.auth(&turn.RequestAttributes{Username: old, Realm: Realm}); ok {
		t.Fatal("expired credentials accepted")
	}
	if _, _, ok := r.auth(&turn.RequestAttributes{Username: "nope", Realm: Realm}); ok {
		t.Fatal("bad username accepted")
	}
}

func TestBucket(t *testing.T) {
	capKbps := 800 // 100 KB/s, burst 100 KB
	b := newBucket(func() int { return capKbps })
	passed := 0
	for i := 0; i < 200; i++ {
		if b.take(1200, false) {
			passed++
		}
	}
	if passed < 60 || passed > 90 {
		t.Fatalf("burst let %d through", passed)
	}
	if !b.take(100, false) {
		t.Fatal("small packets must always pass")
	}
	capKbps = 0
	if !b.take(1<<20, false) {
		t.Fatal("no cap must pass everything")
	}
}

// freeUDPRange finds n consecutive free UDP ports.
func freeUDPRange(t *testing.T, n int) int {
	for base := 52000; base < 60000; base += n + 7 {
		ok := true
		var held []net.PacketConn
		for p := base; p < base+n; p++ {
			c, err := net.ListenPacket("udp4", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				ok = false
				break
			}
			held = append(held, c)
		}
		for _, c := range held {
			_ = c.Close()
		}
		if ok {
			return base
		}
	}
	t.Fatal("no free UDP ports")
	return 0
}

// TestRelayEndToEnd allocates through the relay with pion's TURN client and
// sends a packet both ways between the relayed address and a peer.
func TestRelayEndToEnd(t *testing.T) {
	base := freeUDPRange(t, 4)
	ip := net.ParseIP("127.0.0.1")
	r, err := Start(Config{UDPFirst: base, UDPLast: base + 3, IP: ip, Secret: "k", AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	vc := r.ViewerConfig("t", time.Hour)
	if vc.STUN.URLs[0] != "stun:127.0.0.1:"+strconv.Itoa(base) || vc.TURNUDP.Username == "" || vc.TURNTCP.URLs != nil {
		t.Fatalf("viewer config %+v", vc)
	}
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c, err := turn.NewClient(&turn.ClientConfig{STUNServerAddr: "127.0.0.1:" + strconv.Itoa(base), TURNServerAddr: "127.0.0.1:" + strconv.Itoa(base),
		Conn: conn, Username: vc.TURNUDP.Username, Password: vc.TURNUDP.Credential, Realm: Realm})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Listen(); err != nil {
		t.Fatal(err)
	}
	mapped, err := c.SendBindingRequest()
	if err != nil || !strings.HasPrefix(mapped.String(), "127.0.0.1:") {
		t.Fatalf("STUN: %v %v", mapped, err)
	}
	relayConn, err := c.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	defer relayConn.Close()
	ra := relayConn.LocalAddr().(*net.UDPAddr)
	if ra.Port <= base || ra.Port > base+3 {
		t.Fatalf("relayed port %d outside %d-%d", ra.Port, base+1, base+3)
	}
	if st := r.Stats(); st.Allocations != 1 || st.LastUsed == 0 {
		t.Fatalf("stats %+v", st)
	}

	peer, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// The client must permit the peer before the peer's packets get through.
	if _, err := relayConn.WriteTo([]byte("hello peer"), peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, from, err := peer.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "hello peer" {
		t.Fatalf("peer got %q %v", buf[:n], err)
	}
	if _, err := peer.WriteTo([]byte("hello viewer"), from); err != nil {
		t.Fatal(err)
	}
	_ = relayConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _, err = relayConn.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "hello viewer" {
		t.Fatalf("viewer got %q %v", buf[:n], err)
	}

	// Without AllowPrivate the same peer is refused.
	if PublicPeer(peer.LocalAddr().(*net.UDPAddr).IP, ip) {
		t.Fatal("loopback peer allowed")
	}
}

func TestRelayTCP(t *testing.T) {
	base := freeUDPRange(t, 3)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	r, err := Start(Config{UDPFirst: base, UDPLast: base + 2, TCP: tcpPort, IP: net.ParseIP("127.0.0.1"), Secret: "k", AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	vc := r.ViewerConfig("t", time.Hour)
	c0, err := net.Dial("tcp4", "127.0.0.1:"+strconv.Itoa(tcpPort))
	if err != nil {
		t.Fatal(err)
	}
	c, err := turn.NewClient(&turn.ClientConfig{TURNServerAddr: "127.0.0.1:" + strconv.Itoa(tcpPort),
		Conn: turn.NewSTUNConn(c0), Username: vc.TURNTCP.Username, Password: vc.TURNTCP.Credential, Realm: Realm})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Listen(); err != nil {
		t.Fatal(err)
	}
	relayConn, err := c.Allocate()
	if err != nil {
		t.Fatalf("allocate over TCP: %v", err)
	}
	defer relayConn.Close()
	peer, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer peer.Close()
	if _, err := relayConn.WriteTo([]byte("x"), peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, from, err := peer.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "x" {
		t.Fatalf("peer %q %v", buf[:n], err)
	}
	// The first answer can cross the client's channel binding (pion sends
	// ChannelBind right after the first Send indication) and be dropped by
	// the client; ICE retransmits in real use, so keep answering here.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			_, _ = peer.WriteTo([]byte("back"), from)
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	_ = relayConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _, err = relayConn.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "back" {
		t.Fatalf("viewer %q %v", buf[:n], err)
	}
}
