// Command flylan-server is the standalone FlyLan server: signalling for the
// agents plus the web console. It carries no video, so it runs fine on a small
// LAN box or in Docker.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/flybutter443/FlyLan/internal/proto"
	"github.com/flybutter443/FlyLan/internal/relay"
	"github.com/flybutter443/FlyLan/internal/server"
)

type secrets struct {
	AgentToken  string `json:"agentToken"`
	ViewerKey   string `json:"viewerKey"`
	ControlKey  string `json:"controlKey"`
	RelaySecret string `json:"relaySecret"`
	StateToken  string `json:"stateToken"`
}

func main() {
	addr := flag.String("addr", ":9300", "listen address")
	data := flag.String("data", "data", "data directory (agents list, secrets)")
	relayUDP := flag.String("relay-udp", "", "outside viewers: UDP ports for STUN/TURN, first-last (first listens, the rest relay), e.g. 47800-47831")
	relayTCP := flag.Int("relay-tcp", 0, "outside viewers: TURN over TCP port (0 = none)")
	relayIP := flag.String("relay-ip", "", "the public IPv4 address of this server (needed with -relay-udp)")
	relayCap := flag.Int("relay-cap", 5000, "relay cap towards viewers in kbps (0 = none)")
	flag.Parse()
	if err := os.MkdirAll(*data, 0o700); err != nil {
		log.Fatal(err)
	}
	sec := loadSecrets(filepath.Join(*data, "secrets.json"))
	cfg := server.Config{DataDir: *data, AgentToken: sec.AgentToken, Logf: log.Printf,
		Viewer: func(t string) (bool, bool) {
			if server.Equal(t, sec.ControlKey) {
				return true, true
			}
			return server.Equal(t, sec.ViewerKey), false
		},
		StateAuth: func(t string) bool { return server.Equal(t, sec.StateToken) },
	}
	if *relayUDP != "" {
		var first, last int
		if _, err := fmt.Sscanf(*relayUDP, "%d-%d", &first, &last); err != nil {
			log.Fatalf("-relay-udp: want first-last, got %q", *relayUDP)
		}
		ip := net.ParseIP(*relayIP)
		capKbps := *relayCap
		r, err := relay.Start(relay.Config{UDPFirst: first, UDPLast: last, TCP: *relayTCP, IP: ip, Secret: sec.RelaySecret,
			CapKbps: func() int { return capKbps }, AllowPrivate: os.Getenv("FLYLAN_RELAY_ALLOW_PRIVATE") == "1", Logf: log.Printf})
		if err != nil {
			log.Fatalf("relay: %v", err)
		}
		cfg.Relay = func(who string) *proto.Relay { return r.ViewerConfig(who, server.RelayTTL) }
		cfg.AgentICE = r.AgentICE
	}
	s := server.New(cfg)

	host := "<本机局域网IP>"
	if ip := lanIP(); ip != "" {
		host = ip
	}
	port := *addr
	if i := strings.LastIndex(port, ":"); i >= 0 {
		port = port[i+1:]
	}
	fmt.Printf("\nFlyLan 服务已启动\n  打开多屏监看（只看）: http://%s:%s/?t=%s\n  打开远程控制（可控）: http://%s:%s/?t=%s\n  被控端参数: -server http://%s:%s -token %s\n  状态识别接口: http://%s:%s  令牌: %s\n\n",
		host, port, sec.ViewerKey, host, port, sec.ControlKey, host, port, sec.AgentToken, host, port, sec.StateToken)
	log.Fatal(http.ListenAndServe(*addr, s.Handler()))
}

func loadSecrets(path string) secrets {
	var s secrets
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	if v := os.Getenv("FLYLAN_AGENT_TOKEN"); v != "" {
		s.AgentToken = v
	}
	if v := os.Getenv("FLYLAN_VIEWER_KEY"); v != "" {
		s.ViewerKey = v
	}
	if v := os.Getenv("FLYLAN_STATE_TOKEN"); v != "" {
		s.StateToken = v
	} else if v := os.Getenv("SCREENWALL_STATE_TOKEN"); v != "" {
		s.StateToken = v
	}
	changed := false
	if s.AgentToken == "" {
		s.AgentToken, changed = server.RandomSecret(), true
	}
	if s.ViewerKey == "" {
		s.ViewerKey, changed = server.RandomSecret(), true
	}
	if s.ControlKey == "" {
		s.ControlKey, changed = server.RandomSecret(), true
	}
	if s.RelaySecret == "" {
		s.RelaySecret, changed = server.RandomSecret(), true
	}
	if s.StateToken == "" {
		s.StateToken, changed = server.RandomSecret(), true
	}
	if changed {
		b, _ := json.MarshalIndent(s, "", "  ")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			log.Printf("save secrets: %v", err)
		}
	}
	return s
}

// lanIP prefers a private LAN address (192.168/16, 10/8, 172.16/12) on a
// physical-looking interface; proxy TUN ranges like 198.18/15 are skipped.
func lanIP() string {
	ifs, _ := net.Interfaces()
	best, bestRank := "", 99
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		n := strings.ToLower(it.Name)
		virtual := false
		for _, bad := range []string{"docker", "veth", "br-", "vethernet", "virtualbox", "vmware", "tailscale", "zerotier", "tun", "wsl"} {
			if strings.Contains(n, bad) {
				virtual = true
			}
		}
		addrs, _ := it.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil {
				continue
			}
			ip := ipn.IP.To4()
			rank := 99
			switch {
			case ip[0] == 192 && ip[1] == 168:
				rank = 0
			case ip[0] == 10:
				rank = 1
			case ip[0] == 172 && ip[1]&0xf0 == 16:
				rank = 2
			}
			if virtual {
				rank += 10
			}
			if rank < bestRank {
				best, bestRank = ip.String(), rank
			}
		}
	}
	return best
}
