package flowgw_test

import (
	"testing"
	"time"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/routing"
)

func TestTransportUsesOnlyMissingSameServiceSegments(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	f.reader(topic, f.b)
	f.member(f.a).EstimateTransport()
	f.member(f.b).EstimateTransport()
	req := f.request(topic, f.b)
	supply := f.offer(topic, f.publisher(topic, f.b))
	known := routing.Delay{Duration: 5 * time.Millisecond, Basis: routing.Measured}
	req.Receive.Channels[0].Delay = known
	supply.Send.Channels = append(supply.Send.Channels, flowgw.Channel{ID: "peer", Peer: f.b.ID(), Info: topic.Info})
	id, err := f.member(f.b).Request(f.ctx, req)
	f.must(err)
	f.next(f.a, flowgw.Requested)
	f.must(f.member(f.a).Offer(f.ctx, id, supply))
	e := f.next(f.b, flowgw.Proposed)
	if e.Proposal.Send.Channels[1].Delay.Known() {
		t.Fatal("estimated a direct channel from server handshake")
	}
	if supply.Send.Channels[0].Delay.Known() || e.Path.Steps[1].(routing.Hop).Delay != known {
		t.Fatal("mutated caller declaration or overwrote a measurement")
	}
	up := e.Path.Steps[0].(routing.Hop).Delay
	if up.Basis != routing.Estimated || up.Duration <= 0 {
		t.Fatalf("missing uplink estimate: %+v", up)
	}
	d, err := e.Proposal.Decision()
	f.must(err)
	total := routing.Delay{Duration: up.Duration + known.Duration, Basis: routing.Estimated}
	if got := d.Paths[d.Index].Timing; got.First != total || got.Final != total {
		t.Fatal(got, total)
	}
}
