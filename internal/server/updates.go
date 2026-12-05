package server

import (
	"math/rand/v2"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// Agent updates are handed out in a controlled way. The big files come
// from the center over the internet, which is the slow part, so:
//   - while no PC on a site has the new version, only cloudSlots PCs fetch
//     from the center at once;
//   - once one has it, the others are sent its LAN address and fetch the
//     big files from it (they still check them against the signature),
//     peerSlots at a time.
//
// Agents older than 0.4.1 cannot fetch from peers; they always use the
// center, within cloudSlots.
const (
	cloudSlots   = 2
	peerSlots    = 8
	updateExpiry = 15 * time.Minute // a job with no result by then is retried
	failBackoff  = 10 * time.Minute
)

type updateJob struct {
	sent   time.Time
	cloud  bool
	failed time.Time
}

func privateIP(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && (ip.IsPrivate() || ip.IsLoopback())
}

// sameSite: agents behind the same public address, or all on a private
// network talking to a LAN center.
func sameSite(a, b string) bool {
	return a == b || (privateIP(a) && privateIP(b))
}

// selfUpdating: agents before 0.3.0 have no self-update. They must never
// get an update slot — they would ignore the message and hold the slot
// until it expires, again and again, while the others wait.
func selfUpdating(version string) bool {
	core, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		n[i] = v
	}
	return n[0] > 0 || n[1] >= 3
}

// dispatchLocked tells waiting agents to update. Called with s.mu held.
func (s *Server) dispatchLocked() {
	want := s.cfg.AgentVersion
	if want == "" {
		return
	}
	now := time.Now()
	cloud, total := 0, 0
	for id, j := range s.updates {
		switch {
		case s.agents[id] == nil, !j.failed.IsZero() && now.Sub(j.failed) > failBackoff, j.failed.IsZero() && now.Sub(j.sent) > updateExpiry:
			delete(s.updates, id)
		case j.failed.IsZero():
			total++
			if j.cloud {
				cloud++
			}
		}
	}
	ids := make([]string, 0, len(s.agents))
	for id := range s.agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	changed := false
	for _, id := range ids {
		v := s.known[id]
		if v == nil || v.Version == want || !selfUpdating(v.Version) || s.updates[id] != nil {
			continue
		}
		var peers []string
		if len(v.LAN) > 0 { // 0.4.1+ reports LAN and can fetch from peers
			for _, pid := range ids {
				p := s.known[pid]
				if p != nil && pid != id && p.Version == want && len(p.LAN) > 0 && sameSite(p.Addr, v.Addr) {
					peers = append(peers, p.LAN...)
				}
			}
		}
		usePeers := len(peers) > 0 && len(v.LAN) > 0
		status := ""
		switch {
		case usePeers && total < peerSlots:
			rand.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
			if len(peers) > 6 {
				peers = peers[:6]
			}
			s.updates[id] = &updateJob{sent: now}
			total++
			status = "开始更新（从局域网取）"
		case !usePeers && cloud < cloudSlots && total < peerSlots:
			peers = nil
			s.updates[id] = &updateJob{sent: now, cloud: true}
			cloud++
			total++
			status = "开始更新（从中心下载）"
		default:
			if v.UpdateStatus != "排队等待更新" && v.UpdateError == "" {
				v.UpdateStatus = "排队等待更新"
				changed = true
			}
			continue
		}
		v.UpdateStatus, v.UpdateError = status, ""
		changed = true
		s.agents[id].post(proto.Message{Type: proto.TypeUpdate, Version: want, Peers: peers})
	}
	if changed {
		s.broadcastLocked()
	}
}
