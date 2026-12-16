package flowgw_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestNoRouteRevokedChannel(t *testing.T) {
	for _, side := range []string{"up", "down"} {
		t.Run(side, func(t *testing.T) {
			f := newSetup(t)
			topic := f.topic(routing.Info{Kind: routing.Text})
			_, down := f.reader(topic, f.b)
			up := f.publisher(topic, f.b)
			id, err := f.member(f.b).Request(f.ctx, f.request(topic, f.b))
			f.must(err)
			f.next(f.a, flowgw.Requested)
			revoked := up
			if side == "down" {
				revoked = down
			}
			f.rev.Revoke(revoked.IDs()[0], revoked.NotAfter())
			f.must(f.member(f.a).Offer(f.ctx, id, f.offer(topic, up)))

			// 提案只能证明传送未获授权，不能据此推断是哪张凭证被撤销。
			for _, who := range []*stream.Identity{f.a, f.b} {
				e := f.next(who, flowgw.Ended)
				if e.ID != id || e.Reason != "no_route" || e.Proposal == nil {
					t.Fatal("未保留原始结束码和提案")
				}
				decision, err := e.Proposal.Decision()
				if !errors.Is(err, routing.ErrNoRoute) || e.SelectionReason != decision.Reason ||
					!strings.Contains(e.SelectionReason, "未授权传送") || strings.Contains(e.SelectionReason, "撤销") {
					t.Fatalf("应仅报告本机复算的传送授权不足，得到 %q，错误 %v", e.SelectionReason, err)
				}
				if err := f.member(who).Accept(f.ctx, id); !errors.Is(err, node.ErrDenied) {
					t.Fatalf("已结束的需求仍可确认，错误 %v", err)
				}
			}
		})
	}
}

func TestRevokedAfterProposalDoesNotReportNoRoute(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	f.reader(topic, f.b)
	up := f.publisher(topic, f.b)
	id, err := f.member(f.b).Request(f.ctx, f.request(topic, f.b))
	f.must(err)
	f.next(f.a, flowgw.Requested)
	f.must(f.member(f.a).Offer(f.ctx, id, f.offer(topic, up)))
	for _, who := range []*stream.Identity{f.a, f.b} {
		e := f.next(who, flowgw.Proposed)
		d, err := e.Proposal.Decision()
		f.must(err)
		if e.Reason != "" || e.SelectionReason != d.Reason || e.Timing != d.Paths[d.Index].Timing {
			t.Fatal("正常提案应保留选路依据和耗时")
		}
	}
	// 选路时有效，执行前才失效。结束事件不能沿用成功路径的说明或推断排除原因。
	f.rev.Revoke(up.IDs()[0], up.NotAfter())
	f.must(f.member(f.a).Accept(f.ctx, id))
	f.must(f.member(f.b).Accept(f.ctx, id))
	for _, who := range []*stream.Identity{f.a, f.b} {
		e := f.next(who, flowgw.Ended)
		if e.ID != id || e.Reason != "unavailable" || e.SelectionReason != "" || e.Proposal != nil {
			t.Fatal("误报了确认后失效的原因")
		}
	}
}
