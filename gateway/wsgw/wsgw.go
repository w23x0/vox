// Package wsgw 是 WebSocket 入口。
//
//	GET /v1/ws?profile=echo&mode=duplex[&params=<url 编码的 JSON>][&thread=<句柄>][&deliver=<字幕流 ID>]   打开并拥有一个会话
//	                                                                 （deliver：选中的中继把字直接写进本机这条字幕流，见 httpgw 的 /v1/captions）
//	GET /v1/ws?attach=<会话 ID>                                      只读旁听一个已有会话（一对多）
//
// 消息：二进制消息 = gateway.EncodeBinary 帧（音频/图片）；文本消息 = gateway.JSONFrame（文本/控制）。
// 建立后服务端先发一个 "session" 控制帧；客户端发 "end" 控制帧表示输入结束。
// 拥有者断开会取消会话；旁听者断开只是退订。
//
// 属于自家网关协议（试验性，版本见 gateway.ProtocolVersion）：握手响应带 X-Vox-Protocol 头，
// 客户端可用 ?vox_protocol=<版本> 声明自己按哪个版本写的，不兼容时握手回 400。
package wsgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

const (
	audioBuf     = 50  // ≈1s 音频，满了丢旧
	otherBuf     = 512 // 文本/控制，满了踢掉
	writeTimeout = 5 * time.Second
)

type server struct {
	resolve gateway.Resolver
	deliver gateway.Deliverer
	accept  *websocket.AcceptOptions
}

// New 返回 WebSocket 入口的 handler。origins 是允许跨源升级的浏览器来源（scheme://host[:port]）。
//
// coder/websocket 默认只放行同源（Origin 的 host 等于请求 Host），这道检查这里保留，
// 只把白名单加进去，而不是用 InsecureSkipVerify 整个关掉：外层 gateway.Guard 虽然已经查过
// Origin，但 wsgw 不该假设自己一定挂在 Guard 后面——那样哪天换个挂法就成了绕过口子。
//
// deliver 提供 ?deliver= 要的字幕流，可为 nil（这台没有机器身份）。
func New(resolve gateway.Resolver, origins []string, deliver gateway.Deliverer) http.Handler {
	pats := make([]string, len(origins))
	for i, o := range origins {
		pats[i] = gateway.NormalizeOrigin(o) // 带 "://"，库会连 scheme 一起比
	}
	return gateway.WithProtocol(&server{resolve: resolve, deliver: deliver, accept: &websocket.AcceptOptions{OriginPatterns: pats}})
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, err := s.resolve(r)
	if err != nil {
		http.Error(w, err.Error(), gateway.HTTPStatus(err))
		return
	}
	q := r.URL.Query()

	if id := q.Get("attach"); id != "" {
		sess, ok := t.Session(id)
		if !ok {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		c, err := websocket.Accept(w, r, s.accept)
		if err != nil {
			return
		}
		defer c.CloseNow()
		// 旁听者不发数据，但仍要读：WebSocket 的 ping/close 控制帧靠读来处理。
		// CloseRead 在后台读并丢弃，对端关闭时返回的 ctx 被取消。
		ctx := c.CloseRead(r.Context())
		audio, other := subscribe(sess)
		defer audio.Close()
		defer other.Close()
		writeLoop(ctx.Done(), c, sess, audio, other)
		return
	}

	mode := contract.Duplex
	if m := q.Get("mode"); m != "" {
		var ok bool
		if mode, ok = contract.ParseMode(m); !ok {
			http.Error(w, "bad mode", http.StatusBadRequest)
			return
		}
	}
	var params json.RawMessage
	if p := q.Get("params"); p != "" {
		params = json.RawMessage(p)
	}
	d, err := gateway.DeliveryOf(s.deliver, q.Get("deliver"))
	if err != nil {
		http.Error(w, err.Error(), gateway.HTTPStatus(err))
		return
	}
	c, err := websocket.Accept(w, r, s.accept)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	// 连接被 hijack 后，r.Context() 只在 handler 返回时取消；客户端断开要靠读错误发现（见 readLoop）。
	sess, err := t.Open(r.Context(), engine.OpenOptions{Profile: q.Get("profile"), Mode: mode, Params: params, Thread: q.Get("thread"), Deliver: d})
	if err != nil {
		c.Close(websocket.StatusPolicyViolation, truncate(err.Error()))
		return
	}
	audio, other := subscribe(sess)
	sess.Start()
	go readLoop(c, sess)
	// 拥有者不需要 stop 信号：会话一结束 hub 就关闭订阅，writeLoop 写完剩余帧（含 error 帧）自然退出。
	writeLoop(nil, c, sess, audio, other)
}

// subscribe 为一个连接订阅两次：音频 Realtime，其余 Reliable。
func subscribe(sess *engine.Session) (audio, other *hub.Subscription) {
	audio = sess.Subscribe(queue.Realtime, audioBuf, contract.KindAudio)
	other = sess.Subscribe(queue.Reliable, otherBuf, contract.KindText, contract.KindImage, contract.KindControl)
	return audio, other
}

// readLoop 把客户端消息送进会话。读失败（客户端断开/协议错误）即取消会话——级联的起点。
func readLoop(c *websocket.Conn, sess *engine.Session) {
	defer sess.Cancel()
	ctx := sess.Context()
	for {
		// 读用 Background 而不是会话 ctx：coder/websocket 在 Read 的 ctx 取消时会直接关闭连接，
		// 那样会话一结束连接就被掐断，writeLoop 还没写完的尾帧就丢了。
		// 这里的退出条件是连接关闭（writeLoop 写完后 Close，或 handler 返回时 CloseNow）。
		typ, data, err := c.Read(context.Background())
		if err != nil {
			return
		}
		var f contract.Frame
		if typ == websocket.MessageBinary {
			f, err = gateway.DecodeBinary(data)
		} else {
			var j gateway.JSONFrame
			if err = json.Unmarshal(data, &j); err == nil {
				f, err = j.Frame()
			}
		}
		if err != nil {
			c.Close(websocket.StatusUnsupportedData, truncate(err.Error()))
			return
		}
		if f.IsControl(gateway.CtlEnd) {
			sess.CloseInput()
			continue
		}
		if err := sess.Send(ctx, f); err != nil {
			if errors.Is(err, queue.ErrClosed) {
				continue // 输入已结束，后续帧忽略，等输出读完
			}
			return
		}
	}
}

// writeLoop 是该连接唯一的写者：先发 session 帧，然后把两路订阅写出去，直到都关闭或 stop。
// stop 为 nil 时那个 select 分支永远不就绪。
func writeLoop(stop <-chan struct{}, c *websocket.Conn, sess *engine.Session, audio, other *hub.Subscription) {
	if writeFrame(c, contract.Control(gateway.CtlSession, []byte(sess.ID()))) != nil {
		return
	}
	ac, oc := audio.C(), other.C()
	for ac != nil || oc != nil {
		var f contract.Frame
		var ok bool
		select {
		case f, ok = <-ac:
			if !ok {
				ac = nil
				continue
			}
		case f, ok = <-oc:
			if !ok {
				oc = nil
				continue
			}
		case <-stop:
			return
		}
		if writeFrame(c, f) != nil {
			return
		}
	}
	if errors.Is(other.Err(), hub.ErrSlowConsumer) {
		c.Close(websocket.StatusTryAgainLater, "slow consumer")
		return
	}
	c.Close(websocket.StatusNormalClosure, "")
}

func writeFrame(c *websocket.Conn, f contract.Frame) error {
	// 每次写单独限时：卡死的 TCP 连接不该让写者永远挂着。
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if f.Kind == contract.KindAudio || f.Kind == contract.KindImage {
		return c.Write(ctx, websocket.MessageBinary, gateway.EncodeBinary(f))
	}
	b, _ := json.Marshal(gateway.ToJSON(f))
	return c.Write(ctx, websocket.MessageText, b)
}

// truncate 保证 close reason 不超过 WebSocket 规定的 123 字节。
func truncate(s string) string {
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
