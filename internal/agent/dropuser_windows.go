//go:build windows

package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/flybutter443/FlyLan/internal/winproc"
)

// Under the service the agent is SYSTEM: its own "desktop folder" is
// SYSTEM's, and the shell cannot tell it which folder an Explorer window
// shows. So the user's desktop comes from the logged-in user's token, and
// for a drop on a point a short helper (this program with -dropdir) runs as
// that user and answers with the folder.

var errNoUser = errors.New("这台电脑现在没有人登录，没有桌面可放；登录后再拖，或者发送时选「放到这个文件夹」")

func userToken() (windows.Token, error) {
	var tok windows.Token
	if err := windows.WTSQueryUserToken(winproc.OwnSession(), &tok); err != nil {
		return 0, errNoUser
	}
	return tok, nil
}

func dropTargetAsUser(mode string, x, y float64, path string, virtual bool) (string, string, error) {
	if mode == "path" {
		d, err := cleanTargetDir(path)
		return d, "", err
	}
	tok, err := userToken()
	if err != nil {
		return "", "", err
	}
	defer tok.Close()
	desk, err := tok.KnownFolderPath(windows.FOLDERID_Desktop, 0)
	if err != nil {
		return "", "", fmt.Errorf("找不到登录用户的桌面: %v", err)
	}
	if mode == "desktop" {
		return desk, "", nil
	}
	if d := inputDesktop(); d != "" && !strings.EqualFold(d, "Default") {
		return desk, "电脑现在是锁屏或登录界面，已放到桌面", nil
	}
	r, err := runDropHelper(tok, x, y, virtual)
	if err != nil {
		return desk, "没认出松手处的窗口，已放到桌面", nil
	}
	if r.Err != "" || r.Dir == "" {
		return desk, r.Note, nil
	}
	return r.Dir, r.Note, nil
}

type dropAnswer struct {
	Dir  string `json:"dir"`
	Note string `json:"note,omitempty"`
	Err  string `json:"err,omitempty"`
}

func runDropHelper(tok windows.Token, x, y float64, virtual bool) (dropAnswer, error) {
	var ans dropAnswer
	spec := strconv.FormatFloat(x, 'f', 5, 64) + "," + strconv.FormatFloat(y, 'f', 5, 64) + "," + strconv.FormatBool(virtual)
	out, err := runAsUser(tok, "-dropdir", spec)
	if err != nil {
		return ans, err
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &ans); err != nil {
		return ans, fmt.Errorf("drop helper: %v (%q)", err, firstLine(string(out)))
	}
	return ans, nil
}

// runAsUser runs this program with args as the logged-in user on their
// desktop and returns what it printed (10 s at most). A non-zero exit is
// an error.
func runAsUser(tok windows.Token, args ...string) ([]byte, error) {
	exe, err := executable()
	if err != nil {
		return nil, err
	}
	var env *uint16
	if windows.CreateEnvironmentBlock(&env, tok, false) == nil {
		defer windows.DestroyEnvironmentBlock(env)
	}
	outR, outW, err := winproc.Pipe()
	if err != nil {
		return nil, err
	}
	p, err := winproc.Start(winproc.Options{Token: tok, Exe: exe, Args: args, Dir: filepath.Dir(exe),
		Desktop: `winsta0\default`, Env: env, Stdout: outW, Job: encoderJob()})
	windows.CloseHandle(outW)
	out := os.NewFile(uintptr(outR), "helper-stdout")
	defer out.Close()
	if err != nil {
		return nil, err
	}
	defer p.Close()
	timer := time.AfterFunc(10*time.Second, p.Kill)
	defer timer.Stop()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, io.LimitReader(out, 64<<10))
	code, err := p.Wait()
	if err != nil {
		return nil, err
	}
	if code != 0 && args[0] != "-dropdir" { // -dropdir answers its errors as JSON
		return buf.Bytes(), fmt.Errorf("%s exited with %d: %s", args[0], code, firstLine(buf.String()))
	}
	return buf.Bytes(), nil
}

// DropHelper is the -dropdir helper: "x,y,virtual" in, the folder under
// that point as JSON on stdout. It runs as the logged-in user.
func DropHelper(spec string) int {
	var ans dropAnswer
	parts := strings.Split(spec, ",")
	if len(parts) != 3 {
		ans.Err = "bad spec"
	} else {
		x, _ := strconv.ParseFloat(parts[0], 64)
		y, _ := strconv.ParseFloat(parts[1], 64)
		virtual, _ := strconv.ParseBool(parts[2])
		d, note, err := platformDropTarget("point", clamp01(x), clamp01(y), "", virtual)
		ans.Dir, ans.Note = d, note
		if err != nil {
			ans.Err = err.Error()
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(ans)
	if ans.Err != "" {
		return 1
	}
	return 0
}

// startAppAsUser launches a visible GUI program (such as Taskmgr.exe or
// explorer.exe) directly on the logged-in user's desktop, without waiting
// for it to exit and outside encoderJob. When elevate is true and the user
// holds a UAC split admin token, their linked elevated token is used so
// Task Manager opens immediately with no UAC prompt and can manage elevated
// or fullscreen games.
func startAppAsUser(exe string, elevate bool) error {
	tok, err := userToken()
	if err != nil {
		return err
	}
	defer tok.Close()

	runTok := tok
	if elevate {
		if linked, lerr := tok.GetLinkedToken(); lerr == nil {
			defer linked.Close()
			runTok = linked
		}
	}
	var primary windows.Token
	if err := windows.DuplicateTokenEx(runTok, windows.MAXIMUM_ALLOWED, nil, windows.SecurityIdentification, windows.TokenPrimary, &primary); err != nil {
		return fmt.Errorf("duplicate user token: %w", err)
	}
	defer primary.Close()

	var env *uint16
	if windows.CreateEnvironmentBlock(&env, primary, false) == nil {
		defer windows.DestroyEnvironmentBlock(env)
	}
	p, err := winproc.Start(winproc.Options{
		Token:   primary,
		Exe:     exe,
		Dir:     filepath.Dir(exe),
		Desktop: `winsta0\default`,
		Env:     env,
		Visible: true,
	})
	if err != nil {
		return err
	}
	p.Close()
	return nil
}
