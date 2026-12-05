// Command flylan-probe is a headless viewer for testing: it connects
// to every online agent like the wall page does, counts frames and bytes,
// switches one agent to high quality half way, and can dump the received
// H.264 so ffprobe can check it decodes.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/h264writer"

	"github.com/flybutter443/FlyLan/internal/proto"
)

type viewer struct {
	agent    proto.AgentView
	pc       *webrtc.PeerConnection
	dc       *webrtc.DataChannel
	frames   atomic.Int64
	bytes    atomic.Int64
	answered chan string
	lastStat atomic.Value // proto.Stat
	dump     *h264writer.H264Writer
	connAt   time.Time
	firstAt  atomic.Int64
	mu       sync.Mutex
}

func main() {
	server := flag.String("server", "http://127.0.0.1:9300", "wall server")
	key := flag.String("key", "", "viewer ticket (standalone: the viewer key)")
	secs := flag.Int("seconds", 6, "seconds per phase")
	dump := flag.String("dump", "", "write the first agent's stream (both phases) to this .h264 file")
	input := flag.Bool("input", false, "send a few keyboard/mouse messages to the first agent at the end")
	flag.Parse()

	u, _ := url.Parse(*server)
	u.Scheme = "ws"
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/viewer"
	u.RawQuery = "t=" + url.QueryEscape(*key)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*secs*2+30)*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, u.String(), nil)
	if err != nil {
		log.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	var first proto.Message
	for first.Type != proto.TypeAgents {
		if err := wsjson.Read(ctx, c, &first); err != nil {
			log.Fatal(err)
		}
		if first.Type == proto.TypeWelcome {
			fmt.Printf("link allows control: %v\n", first.Control)
		}
	}
	var online []proto.AgentView
	for _, a := range first.Agents {
		if a.Online {
			online = append(online, a)
		}
	}
	if len(online) == 0 {
		log.Fatal("no online agents")
	}
	views := map[string]*viewer{}
	var wmu sync.Mutex
	send := func(m proto.Message) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = wsjson.Write(ctx, c, m)
	}
	go func() {
		for {
			var m proto.Message
			if wsjson.Read(ctx, c, &m) != nil {
				return
			}
			if v := views[m.Session]; v != nil {
				switch m.Type {
				case proto.TypeAnswer:
					v.answered <- m.SDP
				case proto.TypeError, proto.TypeClose:
					log.Printf("%s: %s %s", v.agent.Name, m.Type, m.Error)
				}
			}
		}
	}()

	for i, a := range online {
		v := &viewer{agent: a, answered: make(chan string, 1)}
		views["s"+a.ID] = v
		if i == 0 && *dump != "" {
			w, err := h264writer.New(*dump)
			if err != nil {
				log.Fatal(err)
			}
			v.dump = w
			defer w.Close()
		}
		if err := v.connect(send, "s"+a.ID); err != nil {
			log.Fatalf("%s: %v", a.Name, err)
		}
	}

	report := func(phase string) {
		ids := make([]string, 0, len(views))
		for id := range views {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			v := views[id]
			f, b := v.frames.Swap(0), v.bytes.Swap(0)
			st, _ := v.lastStat.Load().(proto.Stat)
			first := "-"
			if t := v.firstAt.Load(); t > 0 {
				first = time.Duration(t - v.connAt.UnixNano()).Round(time.Millisecond).String()
			}
			fmt.Printf("%-6s %-10s fps=%5.1f kbps=%6.0f  agent:{q=%s fps=%d %dx%d enc=%s src=%s lag=%dms down=%v} first-frame=%s state=%s\n",
				phase, v.agent.Name, float64(f)/float64(*secs), float64(b)*8/1000/float64(*secs),
				st.Quality, st.FPS, st.Width, st.Height, st.Encoder, st.Source, st.Lag, st.Reduced, first, v.pc.ConnectionState())
		}
	}
	time.Sleep(time.Duration(*secs) * time.Second)
	report("low")
	firstView := views["s"+online[0].ID]
	_ = firstView.dc.SendText(`{"q":"high"}`)
	time.Sleep(time.Duration(*secs) * time.Second)
	report("high")
	if *input {
		for _, m := range []string{`{"i":"m","x":0.25,"y":0.75}`, `{"i":"b","b":0,"d":true}`, `{"i":"b","b":0}`,
			`{"i":"k","c":"KeyA","d":true}`, `{"i":"w","dy":120}`, `{"i":"r","dx":5,"dy":-3}`} {
			_ = firstView.dc.SendText(m)
		}
		time.Sleep(500 * time.Millisecond) // KeyA is left held: closing must release it
		fmt.Println("input sent")
	}
	for _, v := range views {
		_ = v.pc.Close()
	}
}

func (v *viewer) connect(send func(proto.Message), session string) error {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return err
	}
	v.pc = pc
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return err
	}
	dc, err := pc.CreateDataChannel("ctl", nil)
	if err != nil {
		return err
	}
	v.dc = dc
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var st proto.Stat
		if json.Unmarshal(m.Data, &st) == nil {
			v.lastStat.Store(st)
		}
	})
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		var lastTS uint32
		started := false
		for {
			p, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			v.bytes.Add(int64(len(p.Payload)))
			if !started || p.Timestamp != lastTS {
				if !started {
					v.firstAt.Store(time.Now().UnixNano())
				}
				started = true
				lastTS = p.Timestamp
				v.frames.Add(1)
			}
			if v.dump != nil {
				v.mu.Lock()
				_ = v.dump.WriteRTP(p)
				v.mu.Unlock()
			}
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}
	<-done
	v.connAt = time.Now()
	send(proto.Message{Type: proto.TypeOffer, Agent: v.agent.ID, Session: session, SDP: pc.LocalDescription().SDP})
	select {
	case sdp := <-v.answered:
		return pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
	case <-time.After(10 * time.Second):
		return fmt.Errorf("no answer")
	}
}
