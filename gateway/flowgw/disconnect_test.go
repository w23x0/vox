package flowgw_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func (f *setup) ended(b *stream.Identity, id, reason string) {
	f.t.Helper()
	for _, who := range []*stream.Identity{f.a, b} {
		e := f.next(who, flowgw.Ended)
		if e.ID != id || e.Reason != reason {
			f.t.Fatalf("want %s %s, got %s %s", id, reason, e.ID, e.Reason)
		}
	}
}

func (f *setup) linkError(l *flowgw.Link, want error) {
	f.t.Helper()
	if frame, err := l.Recv(f.ctx); !errors.Is(err, want) {
		f.t.Fatalf("want %v, got frame %q, err %v", want, frame.Data, err)
	}
}

// 只在握手完成、synctest.Wait 确认写端空闲后挂起后续写入。
type pausedWriter struct {
	stream.Conn
	wait <-chan struct{}
}

func (c *pausedWriter) Send(ctx context.Context, msg []byte) error {
	if c.wait != nil {
		select {
		case <-c.wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.Conn.Send(ctx, msg)
}

func (f *setup) slowConn() (stream.Conn, *pausedWriter) {
	client, server := stream.Pipe()
	w := &pausedWriter{Conn: server}
	go func() { _ = f.srv.Serve(f.ctx, w) }()
	return client, w
}

func (w *pausedWriter) pause(t *testing.T) context.CancelFunc {
	synctest.Wait()
	paused, resume := context.WithCancel(t.Context())
	t.Cleanup(resume)
	w.wait = paused.Done()
	return resume
}

func (f *setup) pauseDownlink(token *stream.Token) (*flowgw.Link, context.CancelFunc) {
	f.t.Helper()
	client, w := f.slowConn()
	l, err := flowgw.Open(f.ctx, client, opts(f.b, token))
	f.must(err)
	f.t.Cleanup(func() { l.Close() })
	return l, w.pause(f.t)
}

func TestFlowDisconnectRequiresNewAgreement(t *testing.T) {
	for _, side := range []string{"up", "down"} {
		t.Run(side, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSetup(t)
				topic := f.topic(routing.Info{Kind: routing.Text})
				pub := f.publisher(topic, f.b)
				sub := f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)
				down, resume := f.pauseDownlink(sub)
				req, offer := f.request(topic, f.b), f.offer(topic, pub)
				first := f.agree(f.a, f.b, req, offer)
				up := f.open(f.a, pub)
				if side == "up" {
					f.must(up.Close())
				} else {
					f.must(down.Close())
				}
				f.ended(f.b, first.ID, "offline")
				if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.a, pub)); !errors.Is(err, node.ErrDenied) {
					t.Fatal("old votes allowed another upload", err)
				}
				// 收到 Ended 就能重开同名下行。旧连接迟到的清理不能删掉它。
				next := f.open(f.b, sub)
				resume()
				if side == "up" {
					f.linkError(down, node.ErrOffline)
				} else {
					f.linkError(up, node.ErrOffline)
				}
				synctest.Wait()
				second := f.agree(f.a, f.b, req, offer)
				if second.Shared || second.ID == first.ID {
					t.Fatal("reused disconnected upload", second)
				}
				fresh := f.open(f.a, pub)
				f.must(fresh.Send(f.ctx, contract.Text("new")))
				f.must(fresh.End(f.ctx))
				f.check(next, contract.Text("new"))
				f.end(next)
				f.end(fresh)
				f.ended(f.b, second.ID, "finished")
			})
		})
	}
}

func TestRevokedUploadBeforeOpenEndsReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSetup(t)
		topic := f.topic(routing.Info{Kind: routing.Text})
		down, _ := f.reader(topic, f.b)
		pub := f.publisher(topic, f.b)
		e := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
		synctest.Sleep(time.Second)
		f.rev.Revoke(pub.IDs()[0], pub.NotAfter())
		if n := f.srv.Recheck(); n != 0 {
			t.Fatal("no active upload yet", n)
		}
		if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.a, pub)); !errors.Is(err, stream.ErrRevoked) {
			t.Fatal("reopened revoked upload", err)
		}
		f.ended(f.b, e.ID, "offline")
		f.linkError(down, node.ErrOffline)
	})
}

func TestRevokedDownlinkExcludedBeforeRecheck(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	down, sub := f.reader(topic, f.b)
	offer := f.offer(topic, f.publisher(topic, f.b))
	id, err := f.member(f.b).Request(f.ctx, f.request(topic, f.b))
	f.must(err)
	f.next(f.a, flowgw.Requested)
	f.rev.Revoke(sub.IDs()[0], sub.NotAfter())
	f.must(f.member(f.a).Offer(f.ctx, id, offer))
	f.ended(f.b, id, "no_route")
	if n := f.srv.Recheck(); n != 1 {
		t.Fatal(n)
	}
	f.linkError(down, stream.ErrRevoked)
	if _, err := flowgw.Open(f.ctx, f.dial(), opts(f.b, sub)); !errors.Is(err, stream.ErrRevoked) {
		t.Fatal("reopened revoked downlink", err)
	}
}

func TestOfferCannotBorrowReplacementDownlink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSetup(t)
		topic := f.topic(routing.Info{Kind: routing.Text})
		down, sub := f.reader(topic, f.b)
		pub := f.publisher(topic, f.b)
		req, offer := f.request(topic, f.b), f.offer(topic, pub)
		id, err := f.member(f.b).Request(f.ctx, req)
		f.must(err)
		f.next(f.a, flowgw.Requested)
		f.must(down.Close())
		synctest.Wait()
		next := f.open(f.b, sub)
		f.must(f.member(f.a).Offer(f.ctx, id, offer))
		f.ended(f.b, id, "no_route")
		f.agree(f.a, f.b, req, offer)
		up := f.open(f.a, pub)
		f.must(up.Send(f.ctx, contract.Text("new")))
		f.check(next, contract.Text("new"))
	})
}

func TestSelectedDownlinkLostBeforeSecondVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSetup(t)
		topic := f.topic(routing.Info{Kind: routing.Text})
		down, _ := f.reader(topic, f.b)
		pub := f.publisher(topic, f.b)
		id := f.propose(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
		f.must(f.member(f.b).Accept(f.ctx, id))
		f.must(down.Close())
		f.ended(f.b, id, "offline")
	})
}

func TestSharedFlowCancelAndRejoin(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	pub := f.publisher(topic, f.b, f.c)
	offer := f.offer(topic, pub)
	b, sub := f.reader(topic, f.b)
	first := f.agree(f.a, f.b, f.request(topic, f.b), offer)
	up := f.open(f.a, pub)
	c, _ := f.reader(topic, f.c)
	other := f.agree(f.a, f.c, f.request(topic, f.c), offer)
	if !other.Shared {
		t.Fatal("missing shared upload")
	}
	f.must(f.member(f.b).Cancel(f.ctx, first.ID))
	f.ended(f.b, first.ID, "cancelled")
	f.linkError(b, node.ErrOffline)
	again := f.open(f.b, sub)
	f.must(up.Send(f.ctx, contract.Text("only C")))
	f.check(c, contract.Text("only C"))

	second := f.agree(f.a, f.b, f.request(topic, f.b), offer)
	if !second.Shared || second.ID == first.ID {
		t.Fatal("expected a fresh subscription to the live upload")
	}
	f.must(up.Send(f.ctx, contract.Text("both")))
	f.check(again, contract.Text("both"))
	f.check(c, contract.Text("both"))
	f.must(c.Close())
	f.ended(f.c, other.ID, "offline")
	f.must(up.Send(f.ctx, contract.Text("only B")))
	f.check(again, contract.Text("only B"))
	f.must(up.End(f.ctx))
	f.end(again)
	f.end(up)
	f.ended(f.b, second.ID, "finished")
}

func TestRevokedUploadEndsOnlyItsGroup(t *testing.T) {
	f := newSetup(t)
	topic := f.topic(routing.Info{Kind: routing.Text})
	pub := f.publisher(topic, f.b, f.c)
	b, _ := f.reader(topic, f.b)
	c, _ := f.reader(topic, f.c)
	first := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
	up := f.open(f.a, pub)
	second := f.agree(f.a, f.c, f.request(topic, f.c), f.offer(topic, pub))
	// 同一来源、同一通道名、独立发布凭证。
	independent := f.publisher(topic, f.d)
	d, _ := f.reader(topic, f.d)
	other := f.agree(f.a, f.d, f.request(topic, f.d), f.offer(topic, independent))
	alive := f.open(f.a, independent)

	f.rev.Revoke(pub.IDs()[0], pub.NotAfter())
	if n := f.srv.Recheck(); n != 1 {
		t.Fatal(n)
	}
	f.linkError(up, stream.ErrRevoked)
	f.linkError(b, node.ErrOffline)
	f.linkError(c, node.ErrOffline)
	want := map[string]bool{first.ID: true, second.ID: true}
	for range 2 {
		e := f.next(f.a, flowgw.Ended)
		if !want[e.ID] || e.Reason != "offline" {
			t.Fatal(e)
		}
		delete(want, e.ID)
	}
	if f.next(f.b, flowgw.Ended).ID != first.ID || f.next(f.c, flowgw.Ended).ID != second.ID {
		t.Fatal("ended the wrong subscription")
	}
	f.must(alive.Send(f.ctx, contract.Text("only D")))
	f.check(d, contract.Text("only D"))
	f.must(alive.End(f.ctx))
	f.end(d)
	f.end(alive)
	f.ended(f.d, other.ID, "finished")
}

func TestRevokeWhileFinalFrameIsBlocked(t *testing.T) {
	for _, side := range []string{"up", "down"} {
		t.Run(side, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSetup(t)
				topic := f.topic(routing.Info{Kind: routing.Text})
				pub := f.publisher(topic, f.b)
				sub := f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)
				down, resume := f.pauseDownlink(sub)
				e := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
				up := f.open(f.a, pub)
				f.must(up.Send(f.ctx, contract.Text("blocked")))
				f.must(up.End(f.ctx))
				synctest.Wait()

				token, cut, peer := pub, up, down
				if side == "down" {
					token, cut, peer = sub, down, up
				}
				f.rev.Revoke(token.IDs()[0], token.NotAfter())
				if n := f.srv.Recheck(); n != 1 {
					t.Fatal(n)
				}
				synctest.Wait()
				resume()
				f.linkError(cut, stream.ErrRevoked)
				f.linkError(peer, node.ErrOffline)
				f.ended(f.b, e.ID, "offline")
			})
		})
	}
}

func TestRevokedMembershipStopsDeliveryBeforeControlReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSetup(t)
		f.must(f.member(f.b).Close())
		synctest.Wait()
		member := f.tokens[f.b.ID()]
		conn, writer := f.slowConn()
		b, err := flowgw.Join(f.ctx, conn, opts(f.b, member))
		f.must(err)
		t.Cleanup(func() { b.Close() })
		f.members[f.b.ID()] = b

		topic := f.topic(routing.Info{Kind: routing.Text})
		pub := f.publisher(topic, f.b, f.c)
		down, _ := f.reader(topic, f.b)
		e := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
		up := f.open(f.a, pub)
		c, _ := f.reader(topic, f.c)
		f.agree(f.a, f.c, f.request(topic, f.c), f.offer(topic, pub))

		resume := writer.pause(t)
		f.rev.Revoke(member.IDs()[0], member.NotAfter())
		if n := f.srv.Recheck(); n != 1 {
			t.Fatal(n)
		}
		f.must(up.Send(f.ctx, contract.Text("only C")))
		f.check(c, contract.Text("only C"))
		synctest.Wait()
		resume()
		f.linkError(down, node.ErrOffline)
		if got := f.next(f.a, flowgw.Ended); got.ID != e.ID || got.Reason != "offline" {
			t.Fatal(got)
		}
		if _, err := b.Recv(f.ctx); !errors.Is(err, stream.ErrRevoked) {
			t.Fatal(err)
		}
	})
}

func TestReadySurvivesSilenceUntilFirstFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupWithTimeout(t, 2*time.Minute)
		topic := f.topic(routing.Info{Kind: routing.Text})
		down, _ := f.reader(topic, f.b)
		pub := f.publisher(topic, f.b)
		e := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
		synctest.Sleep(time.Minute)
		up := f.open(f.a, pub)
		f.must(up.Send(f.ctx, contract.Text("first")))
		f.must(up.End(f.ctx))
		f.check(down, contract.Text("first"))
		f.end(down)
		f.end(up)
		f.ended(f.b, e.ID, "finished")
	})
}

func TestSilentUploadStillExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupWithTimeout(t, 2*time.Minute)
		topic := f.topic(routing.Info{Kind: routing.Text})
		down, _ := f.reader(topic, f.b)
		p := flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{f.b.ID()}}
		pub, err := p.Issue(f.srv.Identity, f.a.ID(), time.Now().Add(45*time.Second))
		f.must(err)
		e := f.agree(f.a, f.b, f.request(topic, f.b), f.offer(topic, pub))
		synctest.Sleep(46 * time.Second)
		f.ended(f.b, e.ID, "offline")
		f.linkError(down, node.ErrOffline)
	})
}
