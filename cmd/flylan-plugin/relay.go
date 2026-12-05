package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
	"github.com/flybutter443/FlyLan/internal/relay"
	"github.com/flybutter443/FlyLan/internal/server"
	"github.com/flybutter443/FlyLan/sdk"
)

// 外网中转 (0.7.0): the STUN/TURN relay on the center's public ports
// (kernel >=0.8.7 contributes.ports). Without those ports the wall still
// works on the LAN; outside viewers then get no relay.

// defaultCapKbps keeps a relayed wall from eating a small cloud server's
// whole uplink (radar traffic shares it).
const defaultCapKbps = 5000

type relaySettings struct {
	Host    string `json:"host,omitempty"` // overrides the kernel's public host
	CapKbps int    `json:"capKbps"`        // 0 = no cap
}

type relayManager struct {
	dir    string
	secret string

	mu       sync.Mutex
	set      relaySettings
	udp, tcp string // from the kernel, "first-last"
	envHost  string
	r        *relay.Relay
	ip       string
	err      string
	gen      int
}

func newRelayManager(dir, secret string) *relayManager {
	m := &relayManager{dir: dir, secret: secret, set: relaySettings{CapKbps: defaultCapKbps},
		udp: strings.TrimSpace(sdk.PluginEnv("UDP_PORTS")), tcp: strings.TrimSpace(sdk.PluginEnv("TCP_PORTS")),
		envHost: strings.TrimSpace(sdk.PluginEnv("PUBLIC_HOST"))}
	if b, err := os.ReadFile(m.settingsPath()); err == nil {
		_ = json.Unmarshal(b, &m.set)
	}
	return m
}

func (m *relayManager) settingsPath() string { return filepath.Join(m.dir, "relay.json") }

func parseRange(s string) (first, last int, ok bool) {
	a, b, found := strings.Cut(s, "-")
	if !found {
		b = a
	}
	first, err1 := strconv.Atoi(a)
	last, err2 := strconv.Atoi(b)
	return first, last, err1 == nil && err2 == nil && first > 0 && last >= first
}

// start (re)starts the relay with the current settings, retrying every
// minute while the public address cannot be resolved.
func (m *relayManager) start() {
	m.mu.Lock()
	m.gen++
	gen := m.gen
	if m.r != nil {
		m.r.Close()
		m.r = nil
	}
	m.mu.Unlock()
	go func() {
		for {
			err := m.try(gen)
			if err == nil || errors.Is(err, errStale) {
				return
			}
			m.mu.Lock()
			if m.gen != gen {
				m.mu.Unlock()
				return
			}
			m.err = err.Error()
			m.mu.Unlock()
			log.Printf("relay: %v", err)
			time.Sleep(time.Minute)
		}
	}()
}

var errStale = errors.New("settings changed")

var hostPattern = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)*[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func validHost(h string) bool {
	if ip := net.ParseIP(h); ip != nil {
		return ip.To4() != nil
	}
	return len(h) <= 253 && hostPattern.MatchString(h)
}

func (m *relayManager) try(gen int) error {
	m.mu.Lock()
	udp, tcp, host := m.udp, m.tcp, m.set.Host
	if host == "" {
		host = m.envHost
	}
	m.mu.Unlock()
	first, last, ok := parseRange(udp)
	if !ok || last == first {
		m.mu.Lock()
		m.err = ""
		m.mu.Unlock()
		return errStale // nothing to retry: the kernel gave no ports
	}
	tcpPort, _, _ := parseRange(tcp)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ip, err := relay.ResolveIPv4(ctx, host)
	cancel()
	if err != nil {
		return errors.New("找不到中心的公网地址：" + err.Error())
	}
	r, err := relay.Start(relay.Config{UDPFirst: first, UDPLast: last, TCP: tcpPort, IP: ip, Secret: m.secret,
		CapKbps: m.capKbps, AllowPrivate: os.Getenv("FLYLAN_RELAY_ALLOW_PRIVATE") == "1", Logf: log.Printf})
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		r.Close()
		return errStale
	}
	m.r, m.ip, m.err = r, ip.String(), ""
	return nil
}

func (m *relayManager) capKbps() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.set.CapKbps
}

func (m *relayManager) viewer(who string) *proto.Relay {
	m.mu.Lock()
	r := m.r
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	return r.ViewerConfig(who, server.RelayTTL)
}

func (m *relayManager) agentICE() []proto.ICEServer {
	m.mu.Lock()
	r := m.r
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	return r.AgentICE()
}

// state is the relay as the console page shows it.
func (m *relayManager) state() map[string]any {
	m.mu.Lock()
	r := m.r
	out := map[string]any{"udp": m.udp, "tcp": m.tcp, "host": m.set.Host, "envHost": m.envHost, "capKbps": m.set.CapKbps, "error": m.err}
	m.mu.Unlock()
	switch {
	case m.udp == "":
		out["state"] = "noports" // kernel older than 0.8.7, or the pool is used up
	case r != nil:
		out["state"] = "on"
		out["stats"] = r.Stats()
	default:
		out["state"] = "error"
	}
	return out
}

// update saves new settings; a new host restarts the relay.
func (m *relayManager) update(host *string, capKbps *int) error {
	m.mu.Lock()
	restart := false
	if host != nil {
		h := strings.TrimSpace(*host)
		if h != "" && !validHost(h) {
			m.mu.Unlock()
			return errors.New("中转地址只填域名或 IPv4 地址，例如 1.2.3.4")
		}
		restart = h != m.set.Host
		m.set.Host = h
	}
	if capKbps != nil {
		if *capKbps < 0 || *capKbps > 1000000 {
			m.mu.Unlock()
			return errors.New("限速不对")
		}
		m.set.CapKbps = *capKbps
	}
	b, _ := json.MarshalIndent(m.set, "", "  ")
	m.mu.Unlock()
	tmp := m.settingsPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.settingsPath()); err != nil {
		return err
	}
	if restart {
		m.start()
	}
	return nil
}
