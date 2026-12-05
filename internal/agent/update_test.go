package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

// The pinned market key must parse cleanly, and verifySignature must accept a
// valid signed manifest and reject any tampered hash.
func TestVerifyMarketSignature(t *testing.T) {
	if len(trustedKeys()) == 0 {
		t.Fatal("pinned marketKey failed to parse")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	old := testUpdateKey
	testUpdateKey = base64.StdEncoding.EncodeToString(pub)
	defer func() { testUpdateKey = old }()

	mf := []byte(`{"apiVersion":"v1","id":"fly.lan","version":"0.1.0"}`)
	raw := signBundle(t, priv, map[string][]byte{
		"manifest.json": mf,
		agentFile:       []byte("agent-bin"),
		ffmpegFile:      []byte("ffmpeg-bin"),
	})
	files, err := verifySignature(raw)
	if err != nil {
		t.Fatalf("market signature rejected: %v", err)
	}
	h := sha256.Sum256(mf)
	if files["manifest.json"] != hex.EncodeToString(h[:]) {
		t.Fatal("manifest hash mismatch")
	}
	if files[agentFile] == "" || files[ffmpegFile] == "" {
		t.Fatal("agent files not listed")
	}
	// Any change to the listed hashes breaks the signature.
	bad := bytes.Replace(raw, []byte(files[agentFile]), []byte(strings.Repeat("0", 64)), 1)
	if _, err := verifySignature(bad); err == nil {
		t.Fatal("tampered signature accepted")
	}
}

func TestSemver(t *testing.T) {
	cases := []struct {
		a, b string
		less bool
	}{
		{"0.2.0", "0.3.0", true}, {"0.3.0", "0.2.9", false}, {"0.3.0-pre.1", "0.3.0", true},
		{"0.3.0", "0.3.0-pre.1", false}, {"0.3.0-pre.1", "0.3.0-pre.2", true}, {"0.3.0", "0.3.0", false},
		{"dev", "0.3.0", false}, {"0.10.0", "0.9.0", false},
	}
	for _, c := range cases {
		if got := semverLess(c.a, c.b); got != c.less {
			t.Errorf("semverLess(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func signBundle(t *testing.T, priv ed25519.PrivateKey, files map[string][]byte) []byte {
	var list []signedFile
	for p, b := range files {
		h := sha256.Sum256(b)
		list = append(list, signedFile{Path: p, SHA256: hex.EncodeToString(h[:])})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
	var payload bytes.Buffer
	payload.WriteString(sigFormat + "\n")
	for _, f := range list {
		payload.WriteString(f.SHA256 + "  " + f.Path + "\n")
	}
	pub := priv.Public().(ed25519.PublicKey)
	kh := sha256.Sum256(pub)
	raw, _ := json.Marshal(bundleSignature{Format: sigFormat, KeyID: hex.EncodeToString(kh[:8]), Files: list,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload.Bytes()))})
	return raw
}

// TestUpdateFlow runs a whole update against a fake center: the new agent
// and ffmpeg replace the old ones, a bad file is refused, an older signed
// build is ignored.
func TestUpdateFlow(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	old := testUpdateKey
	testUpdateKey = base64.StdEncoding.EncodeToString(pub)
	oldVer := Version
	Version = "0.3.0"
	defer func() { testUpdateKey, Version = old, oldVer }()

	bundle := map[string][]byte{
		"manifest.json": []byte(`{"id":"fly.lan","version":"0.3.1"}`),
		agentFile:       []byte("new agent"),
		ffmpegFile:      []byte("new ffmpeg"),
		"bin/worker":    []byte("worker"),
	}
	var served map[string][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Agent-Token") != "tok" {
			http.Error(w, "no", 403)
			return
		}
		b, ok := served[strings.TrimPrefix(r.URL.Path, "/p/fly.lan/update/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "flylan-agent.exe")
	ff := filepath.Join(dir, "ffmpeg.exe")
	reset := func() {
		_ = os.WriteFile(exe, []byte("old agent"), 0o755)
		_ = os.WriteFile(ff, []byte("old ffmpeg"), 0o755)
		_ = os.Remove(exe + ".old")
		_ = os.Remove(ff + ".old")
	}
	executable = func() (string, error) { return exe, nil }
	restarted, exited := 0, 0
	restartFn = func(string) error { restarted++; return nil }
	exitProcess = func(int) { exited++ }
	defer func() { executable, restartFn, exitProcess = os.Executable, restartSelf, os.Exit }()
	a := &Agent{cfg: Config{Server: srv.URL + "/p/fly.lan", Token: "tok"}, ffmpeg: ff, logf: t.Logf, peers: map[string]*peer{}}

	serve := func(files map[string][]byte, sig []byte) {
		served = map[string][]byte{"SIGNATURE": sig}
		for k, v := range files {
			served[k] = v
		}
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	// Good update.
	reset()
	serve(bundle, signBundle(t, priv, bundle))
	if err := a.update(context.Background(), "0.3.1", nil); err != nil {
		t.Fatal(err)
	}
	if read(exe) != "new agent" || read(ff) != "new ffmpeg" || read(exe+".old") != "old agent" || restarted != 1 || exited != 1 {
		t.Fatalf("update not applied: %q %q restarted=%d exited=%d", read(exe), read(ff), restarted, exited)
	}

	// A file that does not match the signature is refused, nothing changes.
	reset()
	tampered := map[string][]byte{}
	for k, v := range bundle {
		tampered[k] = v
	}
	serve(tampered, signBundle(t, priv, bundle))
	served[agentFile] = []byte("evil agent")
	if err := a.update(context.Background(), "0.3.1", nil); err == nil || read(exe) != "old agent" {
		t.Fatalf("tampered file accepted: err=%v exe=%q", err, read(exe))
	}
	if _, err := os.Stat(exe + ".new"); err == nil {
		t.Fatal(".new left behind")
	}

	// A bundle signed by another key is refused.
	_, other, _ := ed25519.GenerateKey(nil)
	serve(bundle, signBundle(t, other, bundle))
	if err := a.update(context.Background(), "0.3.1", nil); err == nil || !strings.Contains(err.Error(), "不受信任") {
		t.Fatalf("untrusted key: %v", err)
	}

	// An older signed build is ignored.
	reset()
	older := map[string][]byte{}
	for k, v := range bundle {
		older[k] = v
	}
	older["manifest.json"] = []byte(`{"id":"fly.lan","version":"0.2.1"}`)
	serve(older, signBundle(t, priv, older))
	if err := a.update(context.Background(), "0.3.1", nil); err != nil || read(exe) != "old agent" {
		t.Fatalf("downgrade: err=%v exe=%q", err, read(exe))
	}

	// Another plugin's signed bundle is refused.
	otherPkg := map[string][]byte{}
	for k, v := range bundle {
		otherPkg[k] = v
	}
	otherPkg["manifest.json"] = []byte(`{"id":"evil.plugin","version":"9.0.0"}`)
	serve(otherPkg, signBundle(t, priv, otherPkg))
	if err := a.update(context.Background(), "0.3.1", nil); err == nil || read(exe) != "old agent" {
		t.Fatalf("other plugin accepted: %v", err)
	}
}

func TestKeyCodes(t *testing.T) {
	for _, c := range []string{"KeyA", "Digit0", "Enter", "ArrowLeft", "F12", "ShiftLeft", "MetaLeft", "Numpad5", "Space", "Escape"} {
		if _, ok := keyCodes[c]; !ok {
			t.Errorf("missing %s", c)
		}
	}
	if !keyCodes["ArrowLeft"].ext || keyCodes["Numpad4"].ext || keyCodes["Numpad4"].sc != keyCodes["ArrowLeft"].sc {
		t.Error("arrow/numpad extended flag wrong")
	}
}

type recInput struct {
	log     []string
	lockErr error
	sasErr  error
	moveErr error
}

func (r *recInput) moveAbs(x, y float64, v bool) error { r.log = append(r.log, "m"); return r.moveErr }
func (r *recInput) moveRel(dx, dy int) error           { r.log = append(r.log, "r"); return nil }
func (r *recInput) button(b int, d bool) error {
	r.log = append(r.log, map[bool]string{true: "bd", false: "bu"}[d])
	return nil
}
func (r *recInput) wheel(dx, dy int) error { r.log = append(r.log, "w"); return nil }
func (r *recInput) key(k keyDef, d bool) error {
	r.log = append(r.log, map[bool]string{true: "kd", false: "ku"}[d])
	return nil
}
func (r *recInput) keyVK(k keyDef, d bool) error {
	r.log = append(r.log, fmt.Sprintf("%s%#x", map[bool]string{true: "vd", false: "vu"}[d], k.vk))
	return nil
}
func (r *recInput) combo(keys []keyDef) error {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%#x", k.vk)
	}
	r.log = append(r.log, "combo:"+strings.Join(parts, "+"))
	return nil
}
func (r *recInput) lock() error { r.log = append(r.log, "lock"); return r.lockErr }
func (r *recInput) sas() error  { r.log = append(r.log, "sas"); return r.sasErr }

// Input only works on sessions the server marked, and everything held is
// let go when the viewer leaves.
func TestInputGatingAndRelease(t *testing.T) {
	rec := &recInput{}
	a := &Agent{logf: t.Logf, peers: map[string]*peer{}, input: rec, sources: []string{"ddagrab"}}
	viewOnly := &peer{}
	a.onInput(viewOnly, proto.Control{Input: "k", Code: "KeyA", D: true})
	if len(rec.log) != 0 {
		t.Fatal("view-only session injected input")
	}
	p := &peer{control: true}
	a.onInput(p, proto.Control{Input: "k", Code: "KeyA", D: true})
	a.onInput(p, proto.Control{Input: "k", Code: "NoSuchKey", D: true})
	a.onInput(p, proto.Control{Input: "b", B: 0, D: true})
	a.onInput(p, proto.Control{Input: "b", B: 0, D: true})          // duplicate down ignored
	a.onInput(p, proto.Control{Input: "k", Code: "KeyB", D: false}) // never pressed
	a.onInput(p, proto.Control{Input: "m", X: 2, Y: -1})
	a.onInput(viewOnly, proto.Control{Input: "lock"}) // view-only cannot lock
	a.releaseInput(p)
	want := "kd bd m ku bu"
	if got := strings.Join(rec.log, " "); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// lock and Ctrl+Alt+Del let go of held keys first
	rec.log = nil
	a.onInput(p, proto.Control{Input: "k", Code: "ControlLeft", D: true})
	a.onInput(p, proto.Control{Input: "lock"})
	a.onInput(p, proto.Control{Input: "sas"})
	if got := strings.Join(rec.log, " "); got != "kd ku lock sas" {
		t.Fatalf("lock/sas: got %q", got)
	}
	a.peers["s"] = p
	if !a.controlActive(time.Minute) {
		t.Fatal("controlActive false right after input")
	}
}

// Shortcut buttons (0.13.0): a combo goes out as one batch by virtual key;
// an Alt held by virtual key is let go the same way when the viewer leaves;
// unknown keys come back to the page as an error.
func TestShortcutInput(t *testing.T) {
	rec := &recInput{}
	a := &Agent{logf: t.Logf, peers: map[string]*peer{}, input: rec, sources: []string{"ddagrab"}}
	p := &peer{control: true}
	var replies []string
	a.onInput(p, proto.Control{Input: "k", Code: "KeyA", D: true}) // creates the session
	p.input.reply = func(m any) { b, _ := json.Marshal(m); replies = append(replies, string(b)) }
	a.onInput(p, proto.Control{Input: "k", Code: "KeyA", D: false})
	rec.log = nil
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"ControlLeft", "ShiftLeft", "Escape"}})
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"MetaLeft", "KeyD"}})
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"AltLeft", "F4"}})
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"MetaLeft", "Nope"}})
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"KeyA", "KeyB", "KeyC", "KeyD", "KeyE", "KeyF", "KeyG"}}) // too many: ignored
	a.onInput(p, proto.Control{Input: "k", Code: "AltLeft", D: true, VK: true})
	a.onInput(p, proto.Control{Input: "k", Code: "Tab", D: true, VK: true})
	a.onInput(p, proto.Control{Input: "k", Code: "Tab", D: false, VK: true})
	a.releaseInput(p) // viewer left with Alt held
	want := "combo:0xa2+0xa0+0x1b combo:0x5b+0x44 combo:0xa4+0x73 vd0xa4 vd0x9 vu0x9 vu0xa4"
	if got := strings.Join(rec.log, " "); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], `"t":"err"`) || !strings.Contains(replies[0], "Nope") {
		t.Fatalf("replies %v", replies)
	}
	for _, c := range []string{"KeyR", "Digit0", "F12", "MetaLeft", "Escape", "Tab"} {
		if virtualKey(c) == 0 {
			t.Errorf("no virtual key for %s", c)
		}
	}
	if virtualKey("F13") != 0 || virtualKey("Fx") != 0 {
		t.Error("bad F key mapped")
	}
}

// Combo releases held keys/buttons first, and lock/sas/move errors are sent
// back to the page so the operator sees why a click did not work.
func TestComboReleasesHeldAndReportsErrors(t *testing.T) {
	rec := &recInput{
		lockErr: fmt.Errorf("lock boom"),
		sasErr:  fmt.Errorf("sas boom"),
		moveErr: fmt.Errorf("uipi blocked"),
	}
	a := &Agent{logf: t.Logf, peers: map[string]*peer{}, input: rec, sources: []string{"ddagrab"}}
	p := &peer{control: true}
	var replies []string
	a.onInput(p, proto.Control{Input: "k", Code: "AltLeft", D: true, VK: true})
	p.input.reply = func(m any) { b, _ := json.Marshal(m); replies = append(replies, string(b)) }
	a.onInput(p, proto.Control{Input: "b", B: 0, D: true})
	a.onInput(p, proto.Control{Input: "combo", Keys: []string{"MetaLeft", "KeyD"}})
	want := "vd0xa4 bd vu0xa4 bu combo:0x5b+0x44"
	if got := strings.Join(rec.log, " "); got != want {
		t.Fatalf("combo release order: got %q, want %q", got, want)
	}

	a.onInput(p, proto.Control{Input: "lock"})
	a.onInput(p, proto.Control{Input: "sas"})
	a.onInput(p, proto.Control{Input: "m", X: 0.5, Y: 0.5})
	a.onInput(p, proto.Control{Input: "m", X: 0.6, Y: 0.6}) // rate-limited: only one reply
	if len(replies) != 3 {
		t.Fatalf("expected 3 error replies (lock, sas, 1 rate-limited move), got %d: %v", len(replies), replies)
	}
	if !strings.Contains(replies[0], "锁屏失败") || !strings.Contains(replies[1], "Ctrl+Alt+Del 失败") || !strings.Contains(replies[2], "uipi blocked") {
		t.Fatalf("unexpected error replies: %v", replies)
	}
}

// Big files come from LAN peers first; a peer with a wrong file is skipped,
// and the center is used only when no peer works.
func TestUpdateFromPeers(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	old := testUpdateKey
	testUpdateKey = base64.StdEncoding.EncodeToString(pub)
	oldVer := Version
	Version = "0.4.0"
	defer func() { testUpdateKey, Version = old, oldVer }()

	bundle := map[string][]byte{
		"manifest.json": []byte(`{"id":"fly.lan","version":"0.4.1"}`),
		agentFile:       []byte("agent 0.4.1"),
		ffmpegFile:      []byte("ffmpeg same"),
	}
	sig := signBundle(t, priv, bundle)
	centerHits := map[string]int{}
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/update/")
		centerHits[rel]++
		if rel == "SIGNATURE" {
			_, _ = w.Write(sig)
			return
		}
		_, _ = w.Write(bundle[rel])
	}))
	defer center.Close()
	peerFile := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Agent-Token") != "tok" || r.URL.Query().Get("v") != "0.4.1" {
				http.Error(w, "no", 403)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
	}
	bad, good := peerFile("evil"), peerFile("agent 0.4.1")
	defer bad.Close()
	defer good.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "flylan-agent.exe")
	ff := filepath.Join(dir, "ffmpeg.exe")
	_ = os.WriteFile(exe, []byte("agent 0.4.0"), 0o755)
	_ = os.WriteFile(ff, []byte("ffmpeg same"), 0o755)
	executable = func() (string, error) { return exe, nil }
	restartFn = func(string) error { return nil }
	exitProcess = func(int) {}
	defer func() { executable, restartFn, exitProcess = os.Executable, restartSelf, os.Exit }()
	a := &Agent{cfg: Config{Server: center.URL, Token: "tok"}, ffmpeg: ff, logf: t.Logf, peers: map[string]*peer{}}
	host := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	if err := a.update(context.Background(), "0.4.1", []string{host(bad), host(good)}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "agent 0.4.1" {
		t.Fatalf("exe = %q", b)
	}
	if centerHits[agentFile] != 0 || centerHits[ffmpegFile] != 0 {
		t.Fatalf("big files fetched from the center: %v", centerHits)
	}
	// No usable peer: the center serves it.
	_ = os.WriteFile(exe, []byte("agent 0.4.0"), 0o755)
	if err := a.update(context.Background(), "0.4.1", []string{host(bad), "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "agent 0.4.1" || centerHits[agentFile] != 1 {
		t.Fatalf("fallback: exe=%q hits=%v", b, centerHits)
	}
}
