package exchange

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

var errClosed = errors.New("exchange: 已经给完")

// outKey 相同的几份共用一个 Out：同一份内容只写一次，不管几个人收、各走哪条路。
type outKey struct {
	track   string
	want    routing.Info
	process Process
	rate    int
	stream  string
}

func (f *flow) outKey() outKey {
	k := outKey{track: f.want.Track, want: f.want.Info, rate: f.source.Rate, stream: f.source.Stream}
	if f.access.Process != nil {
		k.process = *f.access.Process
	}
	return k
}

// Out 是给出的一份内容。几个人要同一份时，他们的 Started 带着同一个 Out，写一次就行。
type Out struct {
	s    *Session
	key  outKey
	info routing.Info
	ctx  context.Context
	stop context.CancelCauseFunc

	mu     sync.Mutex
	up     *lane            // 中转的上行，几个人共用
	group  string           // up 对应的上传编号
	lanes  map[string]*lane // 每份内容走的那条
	ended  bool
	usage  *contract.Usage
	result error
}

// lane 是一条正在写的路。
type lane struct {
	q    *queue.Queue
	done chan struct{}
}

// Info 是要写入的内容。服务要做处理时，它是处理之前的，和对方要的不同。
func (o *Out) Info() routing.Info { return o.info }

// Done 在没有人收了以后关闭。
func (o *Out) Done() <-chan struct{} { return o.ctx.Done() }

// supply 把一位接好的接收者挂到 Out 上。
func (s *Session) supply(f *flow, m message) {
	key := f.outKey()
	s.mu.Lock()
	o := s.outs[key]
	if o != nil && !o.open() {
		o = nil
	}
	if o == nil {
		o = &Out{s: s, key: key, info: f.input(), lanes: make(map[string]*lane)}
		o.ctx, o.stop = context.WithCancelCause(s.ctx)
		s.outs[key] = o
	}
	f.out = o
	link := f.link
	e := f.event(Started)
	// 在会话锁里挂上，正在收尾的 Out 不会漏掉刚来的人。
	o.mu.Lock()
	if m.Road == Direct {
		l := &lane{q: queue.New(queue.Reliable, queueSize), done: make(chan struct{})}
		o.lanes[f.id] = l
		go o.toPeer(l, link, f)
	} else {
		if o.up == nil || o.group != m.Group {
			o.up, o.group = &lane{q: queue.New(queue.Reliable, queueSize), done: make(chan struct{})}, m.Group
			go o.toServer(o.up, m.Token)
		}
		o.lanes[f.id] = o.up
	}
	o.mu.Unlock()
	s.mu.Unlock()
	s.emit(e)
}

func (o *Out) open() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.ended && o.ctx.Err() == nil
}

// Send 写一帧。中转跟不上时会等，直连的某个人跟不上时只断开他。没有人收了返回错误。
func (o *Out) Send(ctx context.Context, f contract.Frame) error {
	if !validFrame(o.info, f) {
		return node.ErrBadRequest
	}
	o.mu.Lock()
	if o.ended {
		o.mu.Unlock()
		return errClosed
	}
	up := o.up
	var slow []string
	for id, l := range o.lanes {
		if l != up && !l.q.Offer(f) {
			slow = append(slow, id)
		}
	}
	o.mu.Unlock()
	for _, id := range slow {
		_ = o.s.Drop(ctx, id)
	}
	if err := context.Cause(o.ctx); err != nil {
		return err
	}
	if up == nil {
		return nil
	}
	// 上行自己断了时，靠它的几份会各自收到 Ended。
	if err := up.q.Put(ctx, f); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// End 表示给完了。等每个人都收完，返回服务处理的用量（没有处理时为 nil）。
func (o *Out) End(ctx context.Context) (*contract.Usage, error) {
	o.mu.Lock()
	o.ended = true
	var wait []*lane
	for _, l := range o.lanes {
		l.q.Close()
		wait = append(wait, l)
	}
	if o.up != nil {
		o.up.q.Close()
		wait = append(wait, o.up)
	}
	o.mu.Unlock()
	for _, l := range wait {
		select {
		case <-l.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return o.Result()
}

// Result 是上行已经结束时的用量和原因，例如服务的模型出错或额度用完。
func (o *Out) Result() (*contract.Usage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.usage, o.result
}

// leave 在一份内容结束后调用。最后一份离开就停。
func (o *Out) leave(id string) {
	o.mu.Lock()
	l := o.lanes[id]
	delete(o.lanes, id)
	if l != nil && l != o.up && !o.ended {
		l.q.CloseWithError(node.ErrOffline)
	}
	last := len(o.lanes) == 0
	up := o.up
	ended := o.ended
	o.mu.Unlock()
	if !last {
		return
	}
	// 上行还要等服务的回执，里面有用量。
	if up != nil {
		go func() {
			select {
			case <-up.done:
			case <-time.After(5 * time.Second):
			case <-o.s.ctx.Done():
			}
			o.close()
		}()
		if !ended {
			up.q.CloseWithError(node.ErrOffline)
		}
		return
	}
	o.close()
}

func (o *Out) close() {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.lanes) != 0 {
		return
	}
	o.stop(node.ErrOffline)
	if o.s.outs[o.key] == o {
		delete(o.s.outs, o.key)
	}
}

func (o *Out) toServer(l *lane, token string) {
	defer close(l.done)
	usage, err := o.upload(l, token)
	l.q.CloseWithError(node.ErrOffline)
	o.mu.Lock()
	if o.up == l {
		o.usage, o.result = usage, err
	}
	o.mu.Unlock()
}

func (o *Out) upload(l *lane, token string) (*contract.Usage, error) {
	c, err := o.s.opt.Dial(o.ctx)
	if err != nil {
		return nil, err
	}
	call, err := node.Open(o.ctx, c, node.DialOptions{Identity: o.s.opt.Identity, Token: token}, node.Request{Op: node.OpFlow})
	if err != nil {
		return nil, err
	}
	defer call.Close()
	tc := call.Talk()
	if o.key.process != (Process{}) {
		if err := authorize(o.ctx, tc, call.Welcome.Talk, o.key, o.s.opt.Delegate); err != nil {
			return nil, err
		}
	}
	return pump(o.ctx, tc, l.q)
}

func (o *Out) toPeer(l *lane, tc *node.TalkConn, f *flow) {
	defer close(l.done)
	defer tc.Close()
	_, err := pump(o.ctx, tc, l.q)
	l.q.CloseWithError(node.ErrOffline)
	if err == nil {
		_ = o.s.send(o.s.ctx, message{Op: opFinish, ID: f.id})
		return
	}
	o.s.abandon(f)
}

// pump 把队列写完，等对方的回执。
func pump(ctx context.Context, tc *node.TalkConn, q *queue.Queue) (*contract.Usage, error) {
	type receipt struct {
		usage *contract.Usage
		err   error
	}
	got := make(chan receipt, 1)
	go func() {
		m, err := tc.Recv(context.Background())
		switch {
		case err != nil:
			err = node.ErrOffline
		case m.Done:
			err = m.Err
		default:
			err = node.ErrBadRequest
		}
		got <- receipt{m.Usage, err}
	}()
	for {
		select {
		case r := <-got:
			if r.err == nil {
				r.err = node.ErrOffline // 没给完对方就说完了
			}
			return r.usage, r.err
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case f, ok := <-q.C():
			var err error
			if ok {
				err = tc.SendFrame(ctx, f)
			} else if err = q.Err(); err == nil {
				err = tc.SendEnd(ctx)
			}
			if err == nil && ok {
				continue
			}
			if err != nil && q.Err() != nil {
				// 没有人要了。关掉写的一边，取回服务已经用掉的量。
				_ = tc.SendEnd(ctx)
			}
			select {
			case r := <-got:
				if r.err == nil {
					r.err = err
				}
				return r.usage, r.err
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			case <-time.After(30 * time.Second):
				return nil, node.ErrOffline
			}
		}
	}
}
