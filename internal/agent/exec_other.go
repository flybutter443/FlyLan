//go:build !windows

package agent

import "github.com/flybutter443/FlyLan/internal/proto"

func (a *Agent) handleExec(session string, req *proto.ExecReq) {
	a.post(proto.Message{
		Type:     proto.TypeExec,
		Session:  session,
		ExecResp: &proto.ExecResp{Error: "exec primitives are only supported on Windows agents"},
	})
}
