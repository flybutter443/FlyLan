package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version is set at build time to the plugin version the agent ships in.
// A "dev" build never updates itself.
var Version = "dev"

// Self-update. The agent talks to the center over plain HTTP, so nothing it
// downloads is trusted by itself: the plugin bundle carries the market's
// signature (SIGNATURE, ed25519 over the SHA-256 of every file), the agent
// pins the market key, checks the signature, then checks each downloaded
// file against it. A man in the middle can at most stop an update.
const (
	// Pinned public key of the official FlyButter Open-Source Plugin Market (flybutter-oss).
	marketKey     = "JLFF/2qpjq+1a9Ty/J0TL9J1CngJDYiCggjvrYhNAjo="
	pluginID      = "fly.lan"
	sigFormat     = "flybutter-plugin-signature/v1"
	agentFile     = "agent/flylan-agent.exe"
	ffmpegFile    = "agent/ffmpeg.exe"
	updateRetry   = 10 * time.Minute
	maxUpdateSize = 200 << 20
)

// testUpdateKey is an extra trusted key for test builds (-ldflags -X).
var testUpdateKey = ""

// Swapped out by tests.
var (
	executable  = os.Executable
	restartFn   = restartSelf
	exitProcess = os.Exit
)

type signedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type bundleSignature struct {
	Format    string       `json:"format"`
	KeyID     string       `json:"keyId"`
	Files     []signedFile `json:"files"`
	Signature string       `json:"signature"`
}

func trustedKeys() map[string]ed25519.PublicKey {
	out := map[string]ed25519.PublicKey{}
	for _, k := range []string{marketKey, testUpdateKey} {
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		h := sha256.Sum256(raw)
		out[hex.EncodeToString(h[:8])] = ed25519.PublicKey(raw)
	}
	return out
}

// verifySignature returns path → sha256 of a bundle signed by a trusted key.
func verifySignature(raw []byte) (map[string]string, error) {
	var sig bundleSignature
	if err := json.Unmarshal(raw, &sig); err != nil {
		return nil, fmt.Errorf("签名文件格式不对: %w", err)
	}
	if sig.Format != sigFormat {
		return nil, fmt.Errorf("不认识的签名格式 %q", sig.Format)
	}
	pub := trustedKeys()[sig.KeyID]
	if pub == nil {
		return nil, fmt.Errorf("签名密钥 %s 不受信任", sig.KeyID)
	}
	var b bytes.Buffer
	b.WriteString(sigFormat + "\n")
	for _, f := range sig.Files {
		b.WriteString(f.SHA256 + "  " + f.Path + "\n")
	}
	s, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil || !ed25519.Verify(pub, b.Bytes(), s) {
		return nil, errors.New("签名校验失败")
	}
	out := make(map[string]string, len(sig.Files))
	for _, f := range sig.Files {
		out[f.Path] = strings.ToLower(f.SHA256)
	}
	return out, nil
}

// semver compares X.Y.Z[-pre.N]; a pre-release sorts before its release.
func semverLess(a, b string) bool {
	pa, oka := parseSemver(a)
	pb, okb := parseSemver(b)
	if !oka || !okb {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func parseSemver(v string) ([4]int, bool) {
	var out [4]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	core, pre, hasPre := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	out[3] = 1 << 30 // release
	if hasPre {
		_, num, _ := strings.Cut(pre, ".")
		n, err := strconv.Atoi(num)
		if err != nil {
			n = 0
		}
		out[3] = n
	}
	return out, true
}

func fileSHA(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *Agent) updateURL(rel string) (string, error) {
	u, err := url.Parse(a.cfg.Server)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/update/" + rel
	return u.String(), nil
}

func (a *Agent) fetch(ctx context.Context, rel string, limit int64, w io.Writer) error {
	u, err := a.updateURL(rel)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Agent-Token", a.cfg.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && rel == "SIGNATURE" {
		return errors.New("中心上的插件包没有签名，不能自动更新")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s: HTTP %d", rel, resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%s 太大", rel)
	}
	return nil
}

// requestUpdate is called when the server reports a newer agent build.
func (a *Agent) requestUpdate(want string, peers []string) {
	if Version == "dev" || !semverLess(Version, want) {
		return
	}
	a.mu.Lock()
	if a.updating {
		a.mu.Unlock()
		return
	}
	if time.Since(a.updateFailAt) < updateRetry {
		msg := a.updateErr
		a.mu.Unlock()
		a.reportUpdate(msg)
		return
	}
	a.updating = true
	a.mu.Unlock()
	go func() {
		err := a.update(context.Background(), want, peers)
		a.mu.Lock()
		a.updating = false
		if err != nil {
			a.updateFailAt, a.updateErr = time.Now(), err.Error()
		}
		a.mu.Unlock()
		if err != nil {
			a.logf("update to %s failed: %v", want, err)
			a.reportUpdate(err.Error())
		}
	}()
}

func (a *Agent) reportUpdate(msg string) {
	if msg != "" {
		a.post(protoUpdateError(msg))
	}
}

type target struct {
	rel   string
	local string
	want  string
}

func (a *Agent) update(ctx context.Context, want string, peers []string) error {
	a.logf("updating %s → %s (LAN peers %v)", Version, want, peers)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var sigBuf, mfBuf bytes.Buffer
	if err := a.fetch(ctx, "SIGNATURE", 4<<20, &sigBuf); err != nil {
		return err
	}
	files, err := verifySignature(sigBuf.Bytes())
	if err != nil {
		return err
	}
	if err := a.fetch(ctx, "manifest.json", 1<<20, &mfBuf); err != nil {
		return err
	}
	h := sha256.Sum256(mfBuf.Bytes())
	if files["manifest.json"] != hex.EncodeToString(h[:]) {
		return errors.New("manifest.json 与签名不符")
	}
	var mf struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(mfBuf.Bytes(), &mf); err != nil || mf.ID != pluginID {
		return errors.New("签名的不是 FlyLan 插件包")
	}
	if !semverLess(Version, mf.Version) {
		return nil // never go back to an older signed build
	}

	exe, err := executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	targets := []target{{rel: agentFile, local: exe}}
	// Only an ffmpeg we shipped next to the agent is replaced.
	if ff := a.ffmpeg; ff != "" {
		if p, err := filepath.EvalSymlinks(ff); err == nil {
			ff = p
		}
		if filepath.Dir(ff) == filepath.Dir(exe) {
			targets = append(targets, target{rel: ffmpegFile, local: ff})
		}
	}
	var todo []target
	for _, t := range targets {
		t.want = files[t.rel]
		if t.want == "" {
			return fmt.Errorf("签名里没有 %s", t.rel)
		}
		if fileSHA(t.local) != t.want {
			todo = append(todo, t)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	for i, t := range todo {
		if err := a.download(ctx, t, mf.Version, peers, i, len(todo)); err != nil {
			removeNew(todo)
			return err
		}
	}
	if a.controlActive(2 * time.Minute) {
		a.updateStatus("已下载好，等停止控制后重启")
	}
	a.waitIdle(30 * time.Minute)
	a.updateStatus("重启中")
	if err := swapFiles(todo); err != nil {
		removeNew(todo)
		return err
	}
	a.logf("update to %s downloaded, restarting", mf.Version)
	a.closeAll()
	if err := restartFn(exe); err != nil {
		rollback(todo)
		return fmt.Errorf("启动新版本失败: %w", err)
	}
	exitProcess(0)
	return nil
}

// download gets one file into <local>.new: from LAN peers first (a few
// tries), then from the center. Every source is checked against the hash
// from the signature; a wrong file just moves on to the next source.
func (a *Agent) download(ctx context.Context, t target, version string, peers []string, idx, count int) error {
	tmp := t.local + ".new"
	var lastErr error
	try := func(where string, do func(w io.Writer, report func(int)) error) bool {
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			lastErr = err
			return false
		}
		h := sha256.New()
		report := func(pct int) {
			a.updateStatus(fmt.Sprintf("下载中 %d%%（%s）", (idx*100+pct)/count, where))
		}
		report(0)
		err = do(io.MultiWriter(f, h), report)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil && hex.EncodeToString(h.Sum(nil)) != t.want {
			err = fmt.Errorf("%s 与签名不符", t.rel)
		}
		if err != nil {
			lastErr = err
			_ = os.Remove(tmp)
			return false
		}
		return true
	}
	for i, p := range peers {
		if i >= 3 || ctx.Err() != nil {
			break
		}
		u := "http://" + p + "/update/" + t.rel + "?v=" + url.QueryEscape(version)
		ok := try("局域网", func(w io.Writer, report func(int)) error {
			pctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			req, err := http.NewRequestWithContext(pctx, http.MethodGet, u, nil)
			if err != nil {
				return err
			}
			req.Header.Set("X-Agent-Token", a.cfg.Token)
			return get(peerClient, req, maxUpdateSize, w, report)
		})
		if ok {
			a.logf("update: %s from LAN peer %s", t.rel, p)
			return nil
		}
		a.logf("update: LAN peer %s failed for %s: %v", p, t.rel, lastErr)
	}
	ok := try("从中心", func(w io.Writer, report func(int)) error {
		u, err := a.updateURL(t.rel)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Agent-Token", a.cfg.Token)
		return get(http.DefaultClient, req, maxUpdateSize, w, report)
	})
	if ok {
		return nil
	}
	return lastErr
}

// waitIdle holds the restart while someone is using keyboard and mouse.
func (a *Agent) waitIdle(max time.Duration) {
	end := time.Now().Add(max)
	for time.Now().Before(end) && a.controlActive(2*time.Minute) {
		time.Sleep(15 * time.Second)
	}
}

// swapFiles moves each running file aside (Windows allows renaming a
// running exe) and puts the new one in its place.
func swapFiles(todo []target) error {
	for i, t := range todo {
		_ = os.Remove(t.local + ".old")
		if err := os.Rename(t.local, t.local+".old"); err != nil {
			rollback(todo[:i])
			return err
		}
		if err := os.Rename(t.local+".new", t.local); err != nil {
			_ = os.Rename(t.local+".old", t.local)
			rollback(todo[:i])
			return err
		}
	}
	return nil
}

func rollback(done []target) {
	for _, t := range done {
		_ = os.Rename(t.local, t.local+".new")
		_ = os.Rename(t.local+".old", t.local)
	}
	removeNew(done)
}

func removeNew(todo []target) {
	for _, t := range todo {
		_ = os.Remove(t.local + ".new")
	}
}

// restartArgs drops an old -wait-pid and asks the new process to wait for
// this one, so it can take the UDP port and the files are free.
func restartArgs() []string {
	var out []string
	for _, a := range os.Args[1:] {
		if strings.HasPrefix(a, "-wait-pid") || strings.HasPrefix(a, "--wait-pid") {
			continue
		}
		out = append(out, a)
	}
	return append(out, "-wait-pid="+strconv.Itoa(os.Getpid()))
}

// CleanupOld removes the files a previous update moved aside.
func CleanupOld(ffmpeg string) {
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + ".old")
		_ = os.Remove(filepath.Join(filepath.Dir(exe), "ffmpeg.exe.old"))
	}
	if ffmpeg != "" {
		_ = os.Remove(ffmpeg + ".old")
	}
}
