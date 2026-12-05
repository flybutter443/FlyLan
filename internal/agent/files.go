package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"
)

// File drop. A controlling page opens a data channel "file" per drop and
// sends, in order:
//
//	{"t":"batch","mode":"point","x":..,"y":..}   drop point in the picture
//	{"t":"batch","mode":"desktop"} | {"t":"batch","mode":"path","path":"D:\\x"}
//	{"t":"file","name":"dir/a.txt","size":123}   then binary chunks, then
//	{"t":"end"}                                  …more files…
//	{"t":"done"}
//
// The agent answers {"t":"dir","path":..,"note":..} once the folder is
// known, {"t":"saved","name":..,"path":..} per file, {"t":"err","msg":..}
// on failure, and {"t":"done"}. Existing names are never overwritten:
// "a.txt" becomes "a (1).txt", a dropped folder "cfg" becomes "cfg (1)".

type fileMsg struct {
	T    string  `json:"t"`
	Mode string  `json:"mode,omitempty"`
	X    float64 `json:"x,omitempty"`
	Y    float64 `json:"y,omitempty"`
	Path string  `json:"path,omitempty"`
	Name string  `json:"name,omitempty"`
	Size int64   `json:"size,omitempty"`
}

type fileReply struct {
	T    string `json:"t"`
	Path string `json:"path,omitempty"`
	Name string `json:"name,omitempty"`
	Note string `json:"note,omitempty"`
	Msg  string `json:"msg,omitempty"`
}

// dropTarget says where a batch goes. Implemented per platform.
type dropTarget func(mode string, x, y float64, path string, virtual bool) (dir, note string, err error)

type fileRecv struct {
	a     *Agent
	send  func(string) error
	close func()
	mu    sync.Mutex
	dir   string
	tops  map[string]string // dropped top-level folder → name used here
	cur   *os.File
	part  string // temp path of the file being written
	rel   string
	want  int64
	got   int64
	dead  bool
}

func (a *Agent) acceptFiles(dc *webrtc.DataChannel) {
	r := newFileRecv(a, dc.SendText, func() { _ = dc.Close() })
	dc.OnMessage(func(m webrtc.DataChannelMessage) { r.onMessage(m.IsString, m.Data) })
	dc.OnClose(func() { r.abort() })
}

func newFileRecv(a *Agent, send func(string) error, close func()) *fileRecv {
	return &fileRecv{a: a, send: send, close: close, tops: map[string]string{}}
}

func (r *fileRecv) reply(v fileReply) {
	b, _ := json.Marshal(v)
	_ = r.send(string(b))
}

func (r *fileRecv) fail(err error) {
	r.a.logf("file drop: %v", err)
	r.reply(fileReply{T: "err", Msg: err.Error()})
	r.abort()
	r.dead = true
	r.close()
}

// abort drops a half-written file.
func (r *fileRecv) abort() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		_ = r.cur.Close()
		_ = os.Remove(r.part)
		r.cur = nil
	}
}

func (r *fileRecv) onMessage(isString bool, data []byte) {
	if r.dead {
		return
	}
	if !isString {
		r.mu.Lock()
		f := r.cur
		r.mu.Unlock()
		if f == nil {
			r.fail(errors.New("收到了多余的数据"))
			return
		}
		r.got += int64(len(data))
		if r.got > r.want {
			r.fail(fmt.Errorf("%s 比说好的大", r.rel))
			return
		}
		if _, err := f.Write(data); err != nil {
			r.fail(fmt.Errorf("写入 %s 失败: %v", r.rel, err))
		}
		return
	}
	var msg fileMsg
	if json.Unmarshal(data, &msg) != nil {
		return
	}
	switch msg.T {
	case "batch":
		dir, note, err := r.a.dropTarget(msg.Mode, clamp01(msg.X), clamp01(msg.Y), msg.Path, r.a.currentSource() == "gdigrab")
		if err != nil {
			r.fail(err)
			return
		}
		r.dir = dir
		r.a.logf("file drop into %s %s", dir, note)
		r.reply(fileReply{T: "dir", Path: dir, Note: note})
	case "file":
		if err := r.begin(msg.Name, msg.Size); err != nil {
			r.fail(err)
		}
	case "end":
		if err := r.finish(); err != nil {
			r.fail(err)
		}
	case "done":
		r.reply(fileReply{T: "done"})
	}
}

func (r *fileRecv) begin(name string, size int64) error {
	if r.dir == "" {
		return errors.New("还没定好放哪个文件夹")
	}
	if r.cur != nil {
		return errors.New("上一个文件还没传完")
	}
	parts, err := cleanRelPath(name)
	if err != nil {
		return err
	}
	if size < 0 {
		return errors.New("文件大小不对")
	}
	// A dropped folder is renamed once as a whole when its name is taken.
	if len(parts) > 1 {
		top, ok := r.tops[parts[0]]
		if !ok {
			top = uniqueName(r.dir, parts[0])
			r.tops[parts[0]] = top
		}
		parts[0] = top
	}
	final := filepath.Join(append([]string{r.dir}, parts...)...)
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return fmt.Errorf("建文件夹失败: %v", err)
	}
	part := final + ".flylan-part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("不能写入 %s: %v", filepath.Dir(final), err)
	}
	r.mu.Lock()
	r.cur, r.part = f, part
	r.mu.Unlock()
	r.rel, r.want, r.got = strings.Join(parts, "/"), size, 0
	return nil
}

func (r *fileRecv) finish() error {
	r.mu.Lock()
	f, part := r.cur, r.part
	r.cur = nil
	r.mu.Unlock()
	if f == nil {
		return errors.New("没有正在传的文件")
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(part)
		return err
	}
	if r.got != r.want {
		_ = os.Remove(part)
		return fmt.Errorf("%s 没传完整", r.rel)
	}
	target := strings.TrimSuffix(part, ".flylan-part")
	final := filepath.Join(filepath.Dir(target), uniqueName(filepath.Dir(target), filepath.Base(target)))
	if err := os.Rename(part, final); err != nil {
		_ = os.Remove(part)
		return err
	}
	r.reply(fileReply{T: "saved", Name: r.rel, Path: final})
	return nil
}

var reservedNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true}

// cleanRelPath splits a dropped relative name and refuses anything that
// could leave the target folder or is not a valid Windows name.
func cleanRelPath(name string) ([]string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || !utf8.ValidString(name) || len(name) > 1024 || strings.HasPrefix(name, "/") {
		return nil, fmt.Errorf("文件名不对: %q", name)
	}
	parts := strings.Split(name, "/")
	if len(parts) > 32 {
		return nil, errors.New("文件夹层数太多")
	}
	for i, p := range parts {
		p = strings.TrimRight(p, " .")
		if p == "" || p == "." || p == ".." || strings.ContainsAny(p, `<>:"|?*`) || len(p) > 255 {
			return nil, fmt.Errorf("文件名不对: %q", name)
		}
		for _, c := range p {
			if c < 32 {
				return nil, fmt.Errorf("文件名不对: %q", name)
			}
		}
		base, _, _ := strings.Cut(p, ".")
		if reservedNames[strings.ToUpper(base)] {
			p = "_" + p
		}
		parts[i] = p
	}
	return parts, nil
}

// uniqueName returns name, or "name (1).ext", "name (2).ext"… for the
// first one that does not exist in dir yet.
func uniqueName(dir, name string) string {
	if _, err := os.Lstat(filepath.Join(dir, name)); os.IsNotExist(err) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if ext == name { // ".gitignore"
		stem, ext = name, ""
	}
	for i := 1; i < 10000; i++ {
		n := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if _, err := os.Lstat(filepath.Join(dir, n)); os.IsNotExist(err) {
			return n
		}
	}
	return fmt.Sprintf("%s (%d)%s", stem, os.Getpid(), ext)
}

// cleanTargetDir accepts a typed folder for group sends: absolute, created
// when missing.
func cleanTargetDir(p string) (string, error) {
	p = strings.TrimSpace(strings.Trim(strings.TrimSpace(p), `"`))
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("文件夹要写完整路径，例如 D:\\游戏\\配置（收到的是 %q）", p)
	}
	p = filepath.Clean(p)
	if err := os.MkdirAll(p, 0o755); err != nil {
		return "", fmt.Errorf("建不了文件夹 %s: %v", p, err)
	}
	return p, nil
}
