package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"

	"github.com/w23x0/Vox/contract"
)

// Conn 是传输层交给流协议的一条通道：有序、可靠、按消息分界、双向。
//
// 同进程（Pipe）、WebSocket（streamws）、WebRTC DataChannel（streamrtc）都实现它，
// 流协议只认这个接口，所以「直连还是经服务器上的节点转发、点对点还是同进程」对上层透明。
type Conn interface {
	Send(ctx context.Context, msg []byte) error
	Recv(ctx context.Context) ([]byte, error)
	Close() error
}

// MaxMessage 是一条消息的上限。DataChannel 在浏览器里单条消息超过 64 KB 不可靠；
// 字幕和 20 ms 音频帧都远小于它。
const MaxMessage = 64 << 10

// ErrConnClosed：通道已关闭。
var ErrConnClosed = errors.New("stream: 连接已关闭")

// ErrTooLarge：消息超过 MaxMessage。
var ErrTooLarge = errors.New("stream: 消息太大")

// ErrBadRequest：收到了不符合协议的消息（如 WebSocket 文本消息）。
var ErrBadRequest = errors.New("stream: 请求格式不对")

// Pipe 返回同进程里相连的一对 Conn。同进程订阅也走完整的握手和凭证检查，
// 和跨机器走的是同一套代码——少一条只在本机才走的路径，就少一处没测到的地方。
func Pipe() (Conn, Conn) {
	ab, ba := make(chan []byte, 64), make(chan []byte, 64)
	done := make(chan struct{})
	once := &sync.Once{}
	return &pipeEnd{in: ba, out: ab, done: done, once: once}, &pipeEnd{in: ab, out: ba, done: done, once: once}
}

type pipeEnd struct {
	in, out chan []byte
	done    chan struct{}
	once    *sync.Once
}

func (p *pipeEnd) Send(ctx context.Context, msg []byte) error {
	if len(msg) > MaxMessage {
		return ErrTooLarge
	}
	select {
	case <-p.done:
		return ErrConnClosed
	default:
	}
	select {
	case p.out <- append([]byte(nil), msg...):
		return nil
	case <-p.done:
		return ErrConnClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pipeEnd) Recv(ctx context.Context) ([]byte, error) {
	select {
	case m := <-p.in:
		return m, nil
	default:
	}
	select {
	case m := <-p.in:
		return m, nil
	case <-p.done:
		// 关闭前已经送达的消息照样交出去（和 TCP 一样）：对端常常是「发一条错误就关」，
		// select 在两边都就绪时随机挑，不补这一步会偶尔把错误原因丢成 ErrConnClosed。
		select {
		case m := <-p.in:
			return m, nil
		default:
		}
		return nil, ErrConnClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pipeEnd) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

// 帧的二进制编码，布局和 gateway.EncodeBinary 相同（版本 1、Kind、Seq、TS、codec 长度、codec、载荷），
// 这里另写一份是为了不让 stream 依赖 gateway（它会把 engine 一起拉进来）。
const (
	frameVersion = 1
	frameHeader  = 19
)

// AppendFrame 把帧按上面的二进制布局追加到 dst。给别的跑在 Conn 上的协议（如节点间调用）复用。
func AppendFrame(dst []byte, f contract.Frame) []byte { return encodeFrame(dst, f) }

// DecodeFrame 是 AppendFrame 的逆操作。
func DecodeFrame(b []byte) (contract.Frame, error) { return decodeFrame(b) }

func encodeFrame(dst []byte, f contract.Frame) []byte {
	dst = append(dst, frameVersion, byte(f.Kind))
	dst = binary.BigEndian.AppendUint64(dst, f.Seq)
	dst = binary.BigEndian.AppendUint64(dst, uint64(f.TS))
	dst = append(dst, byte(len(f.Codec)))
	dst = append(dst, f.Codec...)
	return append(dst, f.Data...)
}

func decodeFrame(b []byte) (contract.Frame, error) {
	if len(b) < frameHeader || b[0] != frameVersion {
		return contract.Frame{}, errors.New("stream: 帧头不对")
	}
	n := int(b[18])
	if len(b) < frameHeader+n {
		return contract.Frame{}, errors.New("stream: 帧被截断")
	}
	return contract.Frame{
		Kind:  contract.Kind(b[1]),
		Seq:   binary.BigEndian.Uint64(b[2:10]),
		TS:    int64(binary.BigEndian.Uint64(b[10:18])),
		Codec: string(b[frameHeader : frameHeader+n]),
		Data:  b[frameHeader+n:],
	}, nil
}
