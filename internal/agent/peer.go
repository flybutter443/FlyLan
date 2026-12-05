package agent

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LAN update sharing: every agent serves its own program and ffmpeg on
// PeerPort to other agents of the same wall (agent token required). An
// updating agent gets the addresses of agents already on the new version
// and fetches the big files from them; it checks every file against the
// signed SIGNATURE from the center, so a bad peer can only waste time.

func (a *Agent) startPeerServer(port int) {
	if port <= 0 {
		return
	}
	ln, err := net.Listen("tcp4", ":"+strconv.Itoa(port))
	if err != nil {
		a.logf("LAN update sharing off: %v", err)
		return
	}
	ensurePeerFirewall(port, a.logf)
	port = ln.Addr().(*net.TCPAddr).Port
	for _, ip := range lanIPs() {
		a.lan = append(a.lan, net.JoinHostPort(ip, strconv.Itoa(port)))
	}
	a.logf("LAN update sharing on %v", a.lan)
	srv := &http.Server{Handler: http.HandlerFunc(a.servePeer), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
}

// lanIPs are this PC's private IPv4 addresses on real adapters.
func lanIPs() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 || !keepInterface(it.Name) {
			continue
		}
		addrs, _ := it.Addrs()
		for _, ad := range addrs {
			if n, ok := ad.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
				out = append(out, n.IP.String())
			}
		}
	}
	return out
}

func (a *Agent) servePeer(w http.ResponseWriter, r *http.Request) {
	if !tokenEqual(r.Header.Get("X-Agent-Token"), a.cfg.Token) {
		http.Error(w, "bad token", http.StatusForbidden)
		return
	}
	if r.URL.Query().Get("v") != Version {
		http.Error(w, "other version", http.StatusNotFound)
		return
	}
	exe, err := executable()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var p string
	switch strings.TrimPrefix(r.URL.Path, "/update/") {
	case agentFile:
		p = exe
	case ffmpegFile:
		if filepath.Dir(a.ffmpeg) != filepath.Dir(exe) {
			http.NotFound(w, r)
			return
		}
		p = a.ffmpeg
	default:
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Raw-Size", strconv.FormatInt(st.Size(), 10))
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func tokenEqual(a, b string) bool {
	if b == "" || len(a) != len(b) {
		return false
	}
	var d byte
	for i := 0; i < len(a); i++ {
		d |= a[i] ^ b[i]
	}
	return d == 0
}

var peerClient = &http.Client{Transport: &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	ResponseHeaderTimeout: 10 * time.Second,
}}

// progressWriter reports download progress every two seconds.
type progressWriter struct {
	w      io.Writer
	n, of  int64
	last   time.Time
	report func(pct int)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n += int64(n)
	if p.of > 0 && time.Since(p.last) > 2*time.Second {
		p.last = time.Now()
		p.report(int(p.n * 100 / p.of))
	}
	return n, err
}

// get fetches url into w. Size for progress comes from X-Raw-Size (the
// center compresses, so Content-Length is not the file size).
func get(c *http.Client, req *http.Request, limit int64, w io.Writer, report func(int)) error {
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	size, _ := strconv.ParseInt(resp.Header.Get("X-Raw-Size"), 10, 64)
	if size <= 0 && resp.Header.Get("Content-Encoding") == "" {
		size = resp.ContentLength
	}
	pw := &progressWriter{w: w, of: size, last: time.Now(), report: report}
	n, err := io.Copy(pw, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("文件太大")
	}
	return nil
}
