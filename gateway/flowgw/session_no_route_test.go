package flowgw

import (
	"errors"
	"strings"
	"testing"

	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestSessionNoRouteRequiresVerifiedProposal(t *testing.T) {
	machineID := func() string {
		id, err := stream.NewIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id.ID()
	}
	a, b, server := machineID(), machineID(), machineID()
	src := routing.Source{Session: "private-room", Origin: a, Track: "private-track"}
	d := routing.Demand{Source: src, Receiver: b, Want: routing.Info{Kind: routing.Text}}
	need := Request{Demand: d, Receive: Resources{Channels: []Channel{{ID: "private-channel", Peer: a, Info: d.Want}}}}
	// 发送端没有声明相应通道，双方的声明未连成路径。
	p := Proposal{Request: need, Send: Resources{Inputs: []routing.Input{routing.Original(src, d.Want)}}, Service: Service{ID: server}}
	receive := func(reason string, proposal *Proposal, cancelled bool) (Event, error) {
		r := &localRequest{d: d, need: &need, cancelled: cancelled}
		s := Session{server: server, requests: map[string]*localRequest{"req": r}}
		return s.receive(message{Op: Ended, ID: "req", Reason: reason, Proposal: proposal})
	}

	e, err := receive("no_route", &p, false)
	decision, planErr := p.Decision()
	if err != nil || !errors.Is(planErr, routing.ErrNoRoute) || e.Reason != "no_route" || e.Proposal != &p ||
		e.SelectionReason != decision.Reason || !strings.Contains(e.SelectionReason, "连成") || strings.Contains(e.SelectionReason, "private") {
		t.Fatalf("无候选路径的诊断 %q，错误 %v", e.SelectionReason, err)
	}
	for _, tc := range []struct {
		reason    string
		proposal  *Proposal
		cancelled bool
	}{
		{"no_route", nil, false},
		{"no_route", &p, true},
		{"offline", nil, false},
		{"远端正文\nvt1.private", nil, false},
	} {
		e, err := receive(tc.reason, tc.proposal, tc.cancelled)
		if err != nil || e.Reason != tc.reason || e.Proposal != nil || e.SelectionReason != "" {
			t.Errorf("无可核实提案时应只保留原因码，错误 %v", err)
		}
	}

	feasible := p
	feasible.Send.Channels = []Channel{{ID: "private-channel", Peer: b, Info: d.Want}}
	tampered := p
	tampered.Request.Receive = Resources{}
	foreign := p
	foreign.Service.ID = machineID()
	invalid := p
	invalid.Send.Inputs = []routing.Input{{}}
	for _, tc := range []struct {
		reason   string
		proposal *Proposal
	}{
		{"no_route", &feasible},
		{"no_route", &tampered},
		{"no_route", &foreign},
		{"no_route", &invalid},
		{"远端正文", &p},
	} {
		e, err := receive(tc.reason, tc.proposal, false)
		if !errors.Is(err, stream.ErrForbidden) || e.SelectionReason != "" || e.Proposal != nil {
			t.Errorf("未拒绝虚假的无路提案，错误 %v", err)
		}
	}
}
