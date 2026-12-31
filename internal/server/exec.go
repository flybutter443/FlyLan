package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/flybutter443/FlyLan/internal/proto"
)

const execTimeout = 30 * time.Second

type execWaiter struct {
	agent string
	ch    chan *proto.ExecResp
}

// ExecAgent forwards one atomic automation primitive over an online agent's
// existing signalling WebSocket and waits for its JSON reply.
func (s *Server) ExecAgent(ctx context.Context, agentID string, action string, params json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	a := s.agents[agentID]
	if a == nil {
		s.mu.Unlock()
		return nil, errAgentOffline
	}
	reqID := randomID()
	waiter := &execWaiter{agent: agentID, ch: make(chan *proto.ExecResp, 1)}
	s.execs[reqID] = waiter
	a.post(proto.Message{
		Type:    proto.TypeExec,
		Session: reqID,
		ExecReq: &proto.ExecReq{Action: action, Params: params},
	})
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.execs, reqID)
		s.mu.Unlock()
	}()

	tctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	select {
	case <-tctx.Done():
		return nil, tctx.Err()
	case resp := <-waiter.ch:
		if resp == nil {
			return nil, errors.New("empty exec reply")
		}
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		if len(resp.Data) == 0 {
			return json.RawMessage(`{"ok":true}`), nil
		}
		return resp.Data, nil
	}
}

func (s *Server) deliverExecLocked(agentID string, m proto.Message) {
	w := s.execs[m.Session]
	if w == nil || w.agent != agentID {
		return
	}
	delete(s.execs, m.Session)
	resp := m.ExecResp
	if resp == nil {
		resp = &proto.ExecResp{Error: m.Error}
	}
	select {
	case w.ch <- resp:
	default:
	}
}

func (s *Server) failAgentExecsLocked(agentID string) {
	for id, w := range s.execs {
		if w.agent == agentID {
			delete(s.execs, id)
			select {
			case w.ch <- &proto.ExecResp{Error: errAgentOffline.Error()}:
			default:
			}
		}
	}
}
