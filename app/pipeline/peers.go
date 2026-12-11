package pipeline

// 「对配对的节点说话」：speak 流水线（麦克风）的一种输出，每个配对的节点一路（连接和选走法在 app/pairing、gateway/peergw）。
//
// 规则（避免同一句话调两次模型、付两份钱）：
//   - 流水线还开着本机要用模型结果的输出（虚拟麦克风、本机字幕）时，本机已经在调模型，配对节点这几路只能走「起点调」：
//     把本机会话的字幕原样转过去（peergw.SpeakOptions.Relay）。字幕的语种就是这条流水线的目标语种。
//   - 只给配对的节点用时，本机不开会话，每一路各自按延迟自动选「起点调 / 终点调」，译成对方要的语种；
//     麦克风的声音分给每一路（采样率和对方要的不同时在这里转换）。
//
// 一路断了会重连几次；对方拒绝（不在名单里、没有能用的走法、凭证不对）就不再试。

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/media/resample"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// PeerTalk 是连上的一路（Callbacks.TalkTo 的结果）。
type PeerTalk struct {
	*peergw.Speaker
	// Release 在这一路结束（Frames 关闭）后调，可为 nil。
	Release func()
}

// TalkRequest 是开一路时交给 Callbacks.TalkTo 的参数。
type TalkRequest struct {
	ID string // 配对的节点的机器身份
	// Relay：本机已经在调模型，只转字幕（Profile、Source 无意义）。
	Relay bool
	// Profile 是本机的模型（起点调时用，终点调时用它签令牌）；空 = 本机没有模型。Source 是说的语种，空 = 自动。
	Profile, Source string
}

// PeerStatus 是一路「对配对的节点说话」的状态。
type PeerStatus struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"` // connecting / running / reconnecting / error
	Detail string `json:"detail,omitempty"`
	// Route / Key 是这一路选的走法（peergw.RouteSelf / RoutePeer）和终点调时用谁的密钥（KeyToken = 我的令牌，KeyOwn = 对方的额度）。
	Route string `json:"route,omitempty"`
	Key   string `json:"key,omitempty"`
}

var (
	peerBackoff  = 2 * time.Second
	peerRetries  = 3
	peerStableIn = 30 * time.Second // 连上超过这么久再断，重试次数清零
)

// peerOut 是一路对配对节点的输出。
type peerOut struct {
	id     string
	cancel context.CancelFunc
	frames chan contract.Frame // 主循环 → 这一路的发送者；满了丢（一路卡住不能拖住整条流水线）
	done   chan struct{}

	// 下面的字段受 Pipeline.mu 保护。
	st PeerStatus
}

// permanent 是重试也没用的错误：对方拒绝、没有走法、凭证不对。
func permanent(err error) bool {
	for _, e := range []error{node.ErrDenied, peergw.ErrNoRoute, peergw.ErrProtocol, stream.ErrBadToken, stream.ErrExpired, stream.ErrRevoked, stream.ErrForbidden, stream.ErrHolder} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// AddPeer 开始对配对的节点 id 说话（已经在说就什么都不做）。
func (p *Pipeline) AddPeer(id string) error {
	if p.cfg.Kind != Speak {
		return errors.New("只有「麦克风」流水线能对配对的节点说话")
	}
	if p.cb.TalkTo == nil {
		return errors.New("这里不支持对配对的节点说话")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("流水线已经停了")
	}
	if _, ok := p.peers[id]; ok {
		return nil
	}
	name := id
	if p.cb.PeerName != nil {
		if n := p.cb.PeerName(id); n != "" {
			name = n
		}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	o := &peerOut{id: id, cancel: cancel, frames: make(chan contract.Frame, 256), done: make(chan struct{}),
		st: PeerStatus{ID: id, Name: name, State: StateConnecting}}
	p.peers[id] = o
	go p.runPeer(ctx, o)
	return nil
}

// RemovePeer 停止对配对的节点 id 说话，等这一路收尾。返回之后还剩几路。
func (p *Pipeline) RemovePeer(id string) int {
	p.mu.Lock()
	o := p.peers[id]
	delete(p.peers, id)
	n := len(p.peers)
	p.mu.Unlock()
	if o != nil {
		o.cancel()
		<-o.done
		p.emit()
	}
	return n
}

// Peers 返回正在对其说话的配对节点。
func (p *Pipeline) Peers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.peers))
	for id := range p.peers {
		out = append(out, id)
	}
	return out
}

// Local 报告这条流水线开着本机要用模型结果的输出（虚拟麦克风 / 本机字幕）。
func (p *Pipeline) Local() bool { return p.cfg.Audio || p.cfg.Captions }

func (p *Pipeline) setPeer(o *peerOut, f func(*PeerStatus)) {
	p.mu.Lock()
	f(&o.st)
	p.mu.Unlock()
	p.emit()
}

// fanout 把一帧交给每一路（不阻塞：哪一路满了就丢给它的这一帧）。
func (p *Pipeline) fanout(f contract.Frame) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, o := range p.peers {
		select {
		case o.frames <- f:
		default:
		}
	}
}

// runPeer 连上、发送、断了重连，直到 ctx 取消或放弃。
func (p *Pipeline) runPeer(ctx context.Context, o *peerOut) {
	defer close(o.done)
	failures := 0
	for {
		started := time.Now()
		err := p.peerOnce(ctx, o)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > peerStableIn {
			failures = 0
		}
		failures++
		if permanent(err) || failures > peerRetries {
			p.setPeer(o, func(s *PeerStatus) { s.State, s.Detail, s.Route, s.Key = StateError, errText(err), "", "" })
			p.peerGone()
			return
		}
		p.setPeer(o, func(s *PeerStatus) { s.State, s.Detail = StateReconnecting, errText(err) })
		select {
		case <-ctx.Done():
			return
		case <-time.After(peerBackoff << (failures - 1)):
		}
	}
}

// peerOnce 连一次，送到这一路结束。正常说完（被停掉）返回 nil。
func (p *Pipeline) peerOnce(ctx context.Context, o *peerOut) error {
	req := TalkRequest{ID: o.id, Relay: p.Local(), Profile: p.profile, Source: p.cfg.Source}
	t, err := p.cb.TalkTo(ctx, req)
	if err != nil {
		return err
	}
	if t.Release != nil {
		defer t.Release()
	}
	sp := t.Speaker
	d := sp.Decision
	p.setPeer(o, func(s *PeerStatus) { s.State, s.Detail, s.Route, s.Key = StateRunning, "", d.Route, d.Key })

	var rs *resample.Resampler
	if !req.Relay && sp.AudioIn != nil {
		if sp.AudioIn.Codec != "" && sp.AudioIn.Codec != contract.CodecPCM16 {
			sp.Close()
			for range sp.Frames() {
			}
			return fmt.Errorf("%w：接收语音的模型要 %s，这里只有 PCM16", peergw.ErrNoRoute, sp.AudioIn.Codec)
		}
		if sp.AudioIn.Rate != 0 && sp.AudioIn.Rate != p.inRate {
			if rs, err = resample.New(p.inRate, sp.AudioIn.Rate, 1); err != nil {
				sp.Close()
				for range sp.Frames() {
				}
				return err
			}
		}
	}
	// 本机这边看得到的输出（起点调时是本机会话的全部输出）这里用不到，但要读，不然会堵住发给对方的字幕。
	ended := make(chan struct{})
	go func() {
		for range sp.Frames() {
		}
		close(ended)
	}()
	for {
		select {
		case <-ctx.Done():
			ectx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = sp.End(ectx)
			cancel()
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				sp.Close()
				<-ended
			}
			return nil
		case <-ended:
			_, err := sp.Result()
			if err == nil {
				err = errors.New("对方结束了")
			}
			return err
		case f := <-o.frames:
			if rs != nil && f.Kind == contract.KindAudio {
				f.Data = resamplePCM(rs, f.Data)
			}
			_ = sp.Send(ctx, f)
		}
	}
}

func resamplePCM(rs *resample.Resampler, b []byte) []byte {
	in := make([]int16, len(b)/2)
	for i := range in {
		in[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	out := rs.Process(nil, in)
	ob := make([]byte, 2*len(out))
	for i, v := range out {
		binary.LittleEndian.PutUint16(ob[2*i:], uint16(v))
	}
	return ob
}

// peerGone：一路放弃了。只给配对的节点用的流水线一路都不剩活的时候整条停下（不然只是在白白开着麦克风）。
func (p *Pipeline) peerGone() {
	if p.Local() {
		return
	}
	p.mu.Lock()
	var last string
	for _, o := range p.peers {
		if o.st.State != StateError {
			p.mu.Unlock()
			return
		}
		last = o.st.Name + "：" + o.st.Detail
	}
	p.mu.Unlock()
	select {
	case p.allPeersDown <- last:
	default:
	}
}

// stopPeers 停掉所有对配对节点的输出（流水线结束时）。
func (p *Pipeline) stopPeers() {
	p.mu.Lock()
	p.closed = true
	ps := make([]*peerOut, 0, len(p.peers))
	for _, o := range p.peers {
		ps = append(ps, o)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, o := range ps {
		o.cancel()
		wg.Go(func() { <-o.done })
	}
	wg.Wait()
}
