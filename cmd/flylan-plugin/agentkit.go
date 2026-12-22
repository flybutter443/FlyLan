package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flybutter443/FlyLan/internal/server"
)

// agentDir holds the Windows agent shipped inside the plugin package:
// flylan-agent.exe, ffmpeg.exe and the install scripts.
func agentDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "agent"
	}
	return filepath.Join(filepath.Dir(exe), "..", "agent")
}

// bundleRoot is the installed plugin package (manifest.json, SIGNATURE).
func bundleRoot() string { return filepath.Join(agentDir(), "..") }

func bundleSigned() bool {
	_, err := os.Stat(filepath.Join(bundleRoot(), "SIGNATURE"))
	return err == nil
}

// updateFiles are what agents may fetch to update themselves. The agent
// checks them against the market signature, so serving them is safe; the
// token only keeps strangers from pulling the package.
var updateFiles = map[string]bool{"SIGNATURE": true, "manifest.json": true,
	"agent/flylan-agent.exe": true, "agent/ffmpeg.exe": true}

func (w *worker) updateFile(rw http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("X-Agent-Token")
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	if !server.Equal(tok, w.secrets.AgentToken) {
		http.Error(rw, "bad token", http.StatusForbidden)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/update/")
	if !updateFiles[rel] {
		http.NotFound(rw, r)
		return
	}
	f, err := os.Open(filepath.Join(bundleRoot(), filepath.FromSlash(rel)))
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(rw, r)
		return
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("X-Raw-Size", strconv.FormatInt(st.Size(), 10))
	// The programs shrink to about half with gzip, and the center's upload
	// is what limits updates. Every agent's HTTP client takes gzip.
	if strings.HasSuffix(rel, ".exe") && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		if gz := gzipped(f, st); gz != nil {
			rw.Header().Set("Content-Encoding", "gzip")
			rw.Header().Set("Content-Type", "application/octet-stream")
			rw.Header().Set("Content-Length", strconv.Itoa(len(gz)))
			_, _ = rw.Write(gz)
			return
		}
		_, _ = f.Seek(0, io.SeekStart)
	}
	http.ServeContent(rw, r, "", st.ModTime(), f)
}

var gzCache sync.Map // path|size|mtime → []byte

func gzipped(f *os.File, st os.FileInfo) []byte {
	key := f.Name() + "|" + strconv.FormatInt(st.Size(), 10) + "|" + st.ModTime().String()
	if v, ok := gzCache.Load(key); ok {
		return v.([]byte)
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := io.Copy(zw, f); err != nil || zw.Close() != nil {
		return nil
	}
	b := buf.Bytes()
	gzCache.Store(key, b)
	return b
}

// agentKit serves the installer zip with this center's address and the
// agent token already filled in, so install.bat asks nothing.
func (w *worker) agentKit(rw http.ResponseWriter, r *http.Request) {
	tk, ok := w.tickets.lookup(r.URL.Query().Get("t"), scopeAgent)
	if !ok {
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = rw.Write([]byte("下载链接已过期，请回到控制台的「FlyLan 远控」页面重新下载。\n"))
		return
	}
	origin := tk.Origin
	if origin == "" {
		scheme := "http"
		if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		origin = scheme + "://" + r.Host
	}
	cfg, _ := json.MarshalIndent(map[string]string{"server": origin + prefix, "token": w.secrets.AgentToken}, "", "  ")

	dir := agentDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		http.Error(rw, "插件包里没有被控端文件", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	now := time.Now()
	add := func(name string, data []byte) error {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: "FlyLan/" + name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == "flylan-agent.json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := add(e.Name(), b); err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := add("flylan-agent.json", cfg); err != nil || zw.Close() != nil {
		http.Error(rw, "zip failed", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "application/zip")
	rw.Header().Set("Content-Disposition", `attachment; filename="FlyLan-agent.zip"`)
	rw.Header().Set("Cache-Control", "no-store")
	_, _ = rw.Write(buf.Bytes())
}

// downloadPage is a top-level page that starts the zip download itself and
// says how to install. It exists because a download started from the
// sandboxed console frame is blocked by Chrome.
func (w *worker) downloadPage(rw http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("t")
	tk, ok := w.tickets.peek(t, scopeAgent)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	if !ok {
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = rw.Write([]byte(downloadHTML("下载链接已过期", `<p class="muted">请回到控制台的「FlyLan 远控」页面，重新点「下载被控端安装包」。</p>`)))
		return
	}
	server := tk.Origin
	if server == "" {
		server = "http://" + r.Host
	}
	server += prefix
	zipURL := "agent.zip?t=" + url.QueryEscape(t)
	body := `<p class="muted">如果没有自动开始下载，点下面的按钮。</p>
<p><a class="btn" id="dl" href="` + html.EscapeString(zipURL) + `" download>下载 FlyLan-agent.zip（约 7 MB）</a></p>
<ol>
<li>把压缩包拷到要受控的 Windows 电脑上（一个包可装多台，U 盘拷也行）。</li>
<li>右键「全部解压缩」，打开解压出的 <b>FlyLan</b> 文件夹，双击 <b>install.bat</b>，弹出管理员确认点「是」。</li>
<li>几秒后电脑会出现在控制台「FlyLan 远控」页的列表里。卸载用同一文件夹里的 uninstall.bat。</li>
</ol>
<p class="muted">安装包已写好中心地址 <code>` + html.EscapeString(server) + `</code> 和令牌，安装时不用填。下载链接 1 小时内有效。</p>
<script>setTimeout(function(){ document.getElementById("dl").click(); }, 400);</script>`
	_, _ = rw.Write([]byte(downloadHTML("下载 FlyLan 被控端", body)))
}

func downloadHTML(title, body string) string {
	return `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>` + title + `</title><link rel="icon" type="image/svg+xml" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'%3E%3Cdefs%3E%3ClinearGradient id='g' x1='0' y1='0' x2='1' y2='1'%3E%3Cstop offset='0' stop-color='%2332d583'/%3E%3Cstop offset='1' stop-color='%23039855'/%3E%3C/linearGradient%3E%3C/defs%3E%3Crect width='32' height='32' rx='8' fill='url%28%23g%29'/%3E%3Cg fill='none' stroke='%23fff' stroke-width='2.6' stroke-linecap='round' stroke-linejoin='round'%3E%3Crect x='6.5' y='8' width='19' height='12.5' rx='2'/%3E%3Cpath d='M12 25h8M16 20.5V25'/%3E%3C/g%3E%3C/svg%3E"><style>
body{margin:0;background:#f8fafc;color:#0f172a;font:15px/1.65 -apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;color-scheme:light dark}
.card{max-width:620px;margin:48px auto;background:#fff;border:1px solid #e2e8f0;border-radius:16px;padding:28px 32px;box-shadow:0 1px 2px rgba(15,23,42,.04)}
h1{font-size:21px;margin:0 0 6px}.muted{color:#64748b;font-size:13.5px}
.btn{display:inline-block;background:#059669;color:#fff;text-decoration:none;font-weight:600;padding:10px 18px;border-radius:10px;margin:6px 0 10px}
.btn:hover{background:#047857}ol{padding-left:20px}li{margin:6px 0}code{background:#f1f5f9;padding:1px 6px;border-radius:6px;font-size:12.5px;word-break:break-all}
@media(prefers-color-scheme:dark){body{background:#0b111b;color:#f1f5f9}.card{background:#121a28;border-color:#233044;box-shadow:0 1px 2px rgba(2,6,23,.38)}.muted{color:#94a3b8}.btn{background:#10b981}.btn:hover{background:#34d399}code{background:#172132;color:#cbd5e1}}
@media(max-width:640px){.card{margin:16px;padding:20px}}
</style></head><body><div class="card"><h1>` + title + `</h1>` + body + `</div></body></html>`
}
