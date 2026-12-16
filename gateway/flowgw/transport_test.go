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
	e := f.agree(f.a, f.b, req, supply)
	if supply.Send.Channels[0].Delay.Known() || e.Path.Steps[1].(routing.Hop).Delay != known {
		t.Fatal("mutated caller declaration or overwrote a measurement")
	}
	up := e.Path.Steps[0].(routing.Hop).Delay
	if up.Basis != routing.Estimated || up.Duration <= 0 {
		t.Fatalf("missing uplink estimate: %+v", up)
	}
}
