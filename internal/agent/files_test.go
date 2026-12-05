package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type dropSession struct {
	t       *testing.T
	r       *fileRecv
	replies []fileReply
	closed  bool
}

func newDrop(t *testing.T, dir string) *dropSession {
	a := &Agent{logf: t.Logf, sources: []string{"ddagrab"},
		dropTarget: func(mode string, x, y float64, path string, virtual bool) (string, string, error) {
			if mode == "path" {
				d, err := cleanTargetDir(path)
				return d, "", err
			}
			return dir, "", nil
		}}
	d := &dropSession{t: t}
	d.r = newFileRecv(a, func(s string) error {
		var v fileReply
		_ = json.Unmarshal([]byte(s), &v)
		d.replies = append(d.replies, v)
		return nil
	}, func() { d.closed = true })
	return d
}

func (d *dropSession) json(v any) {
	b, _ := json.Marshal(v)
	d.r.onMessage(true, b)
}

func (d *dropSession) file(name, body string) {
	d.json(fileMsg{T: "file", Name: name, Size: int64(len(body))})
	for len(body) > 0 {
		n := min(3, len(body))
		d.r.onMessage(false, []byte(body[:n]))
		body = body[n:]
	}
	d.json(fileMsg{T: "end"})
}

func (d *dropSession) last() fileReply { return d.replies[len(d.replies)-1] }

func read(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFileDrop(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "cfg"), 0o755)

	d := newDrop(t, dir)
	d.json(fileMsg{T: "batch", Mode: "point", X: 0.5, Y: 0.5})
	if d.last().T != "dir" || d.last().Path != dir {
		t.Fatalf("dir reply: %+v", d.last())
	}
	d.file("a.txt", "hello world")
	if d.last().T != "saved" || filepath.Base(d.last().Path) != "a (1).txt" {
		t.Fatalf("rename: %+v", d.last())
	}
	if read(t, filepath.Join(dir, "a.txt")) != "old" || read(t, filepath.Join(dir, "a (1).txt")) != "hello world" {
		t.Fatal("existing file touched or new content wrong")
	}
	// A dropped folder whose name is taken is renamed as a whole.
	d.file("cfg/x.ini", "x=1")
	d.file("cfg/sub/y.ini", "y=2")
	if read(t, filepath.Join(dir, "cfg (1)", "x.ini")) != "x=1" || read(t, filepath.Join(dir, "cfg (1)", "sub", "y.ini")) != "y=2" {
		t.Fatal("folder drop wrong")
	}
	d.file("empty.txt", "")
	if read(t, filepath.Join(dir, "empty.txt")) != "" {
		t.Fatal("empty file")
	}
	d.json(fileMsg{T: "done"})
	if d.last().T != "done" || d.closed {
		t.Fatalf("done: %+v closed=%v", d.last(), d.closed)
	}

	// Escapes are refused.
	for _, bad := range []string{"../evil.txt", "a/../../evil.txt", "/etc/x", "C:/x.txt", "x:y.txt", "a\\..\\..\\evil.txt", ""} {
		d := newDrop(t, dir)
		d.json(fileMsg{T: "batch", Mode: "point"})
		d.json(fileMsg{T: "file", Name: bad, Size: 1})
		if d.last().T != "err" || !d.closed {
			t.Errorf("%q accepted: %+v", bad, d.last())
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil.txt")); err == nil {
		t.Fatal("escaped the folder")
	}

	// A cut-off transfer leaves nothing behind.
	d = newDrop(t, dir)
	d.json(fileMsg{T: "batch", Mode: "point"})
	d.json(fileMsg{T: "file", Name: "big.bin", Size: 10})
	d.r.onMessage(false, []byte("12345"))
	d.r.abort()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "big.bin") {
			t.Fatalf("left %s", e.Name())
		}
	}
	// More data than announced is refused.
	d = newDrop(t, dir)
	d.json(fileMsg{T: "batch", Mode: "point"})
	d.json(fileMsg{T: "file", Name: "c.txt", Size: 2})
	d.r.onMessage(false, []byte("123"))
	if d.last().T != "err" {
		t.Fatal("oversize accepted")
	}

	// A typed folder for group sends is created; relative paths refused.
	target := filepath.Join(dir, "new", "folder")
	d = newDrop(t, dir)
	d.json(fileMsg{T: "batch", Mode: "path", Path: target})
	if d.last().Path != target {
		t.Fatalf("path mode: %+v", d.last())
	}
	d = newDrop(t, dir)
	d.json(fileMsg{T: "batch", Mode: "path", Path: "relative\\x"})
	if d.last().T != "err" {
		t.Fatal("relative path accepted")
	}
}

func TestCleanRelPath(t *testing.T) {
	p, err := cleanRelPath("dir/CON.txt")
	if err != nil || p[1] != "_CON.txt" {
		t.Fatalf("reserved name: %v %v", p, err)
	}
	if _, err := cleanRelPath("dir/a?.txt"); err == nil {
		t.Fatal("? accepted")
	}
}
