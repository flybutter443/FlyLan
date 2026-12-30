// Command flylan-agent runs on each managed Windows PC.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/flybutter443/FlyLan/internal/agent"
	"github.com/flybutter443/FlyLan/internal/winsvc"
)

func main() {
	server := flag.String("server", "", "wall server, e.g. http://192.168.1.10:9300")
	token := flag.String("token", "", "agent token printed by the server")
	id := flag.String("id", "", "stable agent id (default: generated once and saved)")
	name := flag.String("name", "", "name on the wall (default: computer name)")
	ffmpeg := flag.String("ffmpeg", "", "ffmpeg path (default: next to this program, then PATH)")
	encoder := flag.String("encoder", "", "force an encoder: native, native_nvenc, native_amf, native_qsv, native_mf, h264_nvenc, h264_amf, h264_qsv, h264_mf, libx264 (default: probe)")
	sources := flag.String("source", "", "capture sources to try, comma separated: dxgi_native,ddagrab_gpu,ddagrab,gdigrab,test")
	udp := flag.Int("udp-port", 9301, "single UDP port for WebRTC (0 = random)")
	low := flag.String("low", "960x30x2000", "wall tiles: WIDTHxFPSxKBPS")
	high := flag.String("high", "1920x60x8000", "enlarged view: WIDTHxFPSxKBPS")
	wanLow := flag.String("wan-low", "640x15x400", "wall tiles for viewers outside this network: WIDTHxFPSxKBPS")
	wanHigh := flag.String("wan-high", "1920x30x4000", "enlarged view for viewers outside this network: WIDTHxFPSxKBPS")
	logFile := flag.String("log", "", "log file (default: flylan-agent.log next to the program on Windows)")
	noControl := flag.Bool("no-control", false, "refuse keyboard and mouse from viewer pages")
	peerPort := flag.Int("peer-port", 9302, "TCP port where other agents fetch updates from this one (0 = off)")
	waitPID := flag.Int("wait-pid", 0, "after a self-update: wait for the old agent to exit")
	asService := flag.Bool("service", false, "Windows: run as the FlyLanAgent service (set by -install-service)")
	child := flag.Bool("child", false, "Windows: the agent the service runs in the console session")
	install := flag.Bool("install-service", false, "Windows: install and start the FlyLanAgent service, then exit")
	uninstall := flag.Bool("uninstall-service", false, "Windows: stop and remove the FlyLanAgent service, then exit")
	noService := flag.Bool("no-service", false, "Windows: run here even when the service could be installed")
	dropdir := flag.String("dropdir", "", "internal: print the folder under a drop point (runs as the logged-in user)")
	lock := flag.Bool("lock", false, "internal: lock this session (runs as the logged-in user)")
	sasPipe := flag.String("sas-pipe", "", "internal: named pipe to the FlyLanAgent service for Ctrl+Alt+Del")
	flag.Parse()

	if *dropdir != "" {
		os.Exit(agent.DropHelper(*dropdir))
	}
	if *lock {
		if err := agent.LockHelper(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		return
	}
	if *install || *uninstall {
		setupLog(*logFile)
		var err error
		if *install {
			err = winsvc.Install(nil)
		} else {
			err = winsvc.Uninstall()
		}
		if err != nil {
			log.Printf("service: %v", err)
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		log.Printf("service: %s done", map[bool]string{true: "install", false: "uninstall"}[*install])
		return
	}
	if *asService || winsvc.IsService() {
		setupLog(filepath.Join(exeDir(), "flylan-service.log"))
		if err := winsvc.Run(log.Printf); err != nil {
			log.Fatalf("service: %v", err)
		}
		return
	}

	setupLog(*logFile)
	if *waitPID > 0 {
		agent.WaitForExit(*waitPID, 15*time.Second)
	}
	mode := ""
	if runtime.GOOS == "windows" {
		mode = "task"
		switch {
		case *child:
			mode = "service"
			agent.EnableServiceChild(log.Printf, *sasPipe)
		case !*noService && winsvc.TakeOver(log.Printf):
			return
		}
	}
	if cfg := readConfig(); cfg != nil {
		if *server == "" {
			*server = cfg.Server
		}
		if *token == "" {
			*token = cfg.Token
		}
		if *name == "" {
			*name = cfg.Name
		}
		if cfg.Control != nil && !*cfg.Control {
			*noControl = true
		}
	}
	if *server == "" || *token == "" {
		log.Fatal("need -server and -token (or flylan-agent.json next to the program)")
	}
	lp, err := agent.ParseProfile("low", *low)
	if err != nil {
		log.Fatal(err)
	}
	hp, err := agent.ParseProfile("high", *high)
	if err != nil {
		log.Fatal(err)
	}
	wlp, err := agent.ParseProfile("wan-low", *wanLow)
	if err != nil {
		log.Fatal(err)
	}
	whp, err := agent.ParseProfile("wan-high", *wanHigh)
	if err != nil {
		log.Fatal(err)
	}
	if *name == "" {
		*name, _ = os.Hostname()
	}
	if *id == "" {
		*id = stableID()
	}
	var src []string
	if *sources != "" {
		src = strings.Split(*sources, ",")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := agent.New(ctx, agent.Config{Server: *server, Token: *token, ID: *id, Name: *name, FFmpeg: *ffmpeg,
		Encoder: *encoder, Sources: src, UDPPort: *udp, Low: lp, High: hp, WANLow: wlp, WANHigh: whp, NoControl: *noControl, PeerPort: *peerPort, Mode: mode, Logf: log.Printf})
	if err != nil {
		log.Fatal(err)
	}
	agent.CleanupOld(*ffmpeg)
	log.Printf("flylan-agent %s starting", agent.Version)
	_ = a.Run(ctx)
}

func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func setupLog(path string) {
	if path == "" && runtime.GOOS == "windows" {
		path = filepath.Join(exeDir(), "flylan-agent.log")
	}
	if path == "" {
		return
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(io.MultiWriter(f, os.Stderr))
}

// stableID is generated on first start and kept next to the program, so a
// renamed PC keeps its tile.
func stableID() string {
	p := filepath.Join(exeDir(), "agent-id.txt")
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	s := hex.EncodeToString(b)
	if err := os.WriteFile(p, []byte(s+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "cannot save agent id:", err)
	}
	return s
}

// fileConfig is flylan-agent.json next to the program, written by the
// installer so the startup task needs no arguments.
type fileConfig struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	Name   string `json:"name"`
	// Control false turns remote keyboard and mouse off on this PC.
	Control *bool `json:"control,omitempty"`
}

func readConfig() *fileConfig {
	b, err := os.ReadFile(filepath.Join(exeDir(), "flylan-agent.json"))
	if err != nil {
		return nil
	}
	b = []byte(strings.TrimPrefix(string(b), "\ufeff")) // PowerShell 5 writes a BOM
	var c fileConfig
	if err := json.Unmarshal(b, &c); err != nil {
		log.Printf("flylan-agent.json: %v", err)
		return nil
	}
	return &c
}
