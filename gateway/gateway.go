// Package gateway 定义网关的线上协议（帧的 JSON 形式与二进制形式）和租户解析，
// 供 httpgw / wsgw / rtcgw 三个入口共用。外部进程想接入 Vox，实现的就是这里的格式。
// 这套自家协议是试验性的，版本号和兼容规则见 protocol.go；说明文档在 docs/dev/protocol.md。
//
// 网关层约定的控制帧（不进模型）：
//
//	"session"  服务端 → 客户端：会话已建立/已订阅，Text 是会话 ID。
//	"end"      客户端 → 服务端：输入结束（对应 Session.CloseInput）。
package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

const (
	CtlSession = "session"
	CtlEnd     = "end"
)

// Resolver 从 HTTP 请求确定租户。
// 本机令牌（见 auth.go）只回答"能不能用这个实例"，不决定租户；以后中继需要多租户令牌时，
// "token → 租户"的映射接在这里。
type Resolver func(r *http.Request) (*engine.Tenant, error)

// HeaderResolver 按 X-Vox-Tenant 头选租户，缺省用 def。
func HeaderResolver(e *engine.Engine, def string) Resolver {
	return func(r *http.Request) (*engine.Tenant, error) {
		id := r.Header.Get("X-Vox-Tenant")
		if id == "" {
			id = def
		}
		t, ok := e.Tenant(id)
		if !ok {
			return nil, fmt.Errorf("%w: %q", engine.ErrUnknownTenant, id)
		}
		return t, nil
	}
}

// JSONFrame 是帧的 JSON 形式：文本/控制帧用 Text，其余用 Data（encoding/json 自动 base64）。
type JSONFrame struct {
	Kind  string `json:"kind"`
	Seq   uint64 `json:"seq"`
	TS    int64  `json:"ts"`
	Codec string `json:"codec,omitempty"`
	Text  string `json:"text,omitempty"`
	Data  []byte `json:"data,omitempty"`
}

// ToJSON 把帧转成 JSON 形式。
func ToJSON(f contract.Frame) JSONFrame {
	j := JSONFrame{Kind: f.Kind.String(), Seq: f.Seq, TS: f.TS, Codec: f.Codec}
	if f.Kind == contract.KindText || f.Kind == contract.KindControl {
		j.Text = string(f.Data)
	} else {
		j.Data = f.Data
	}
	return j
}

// Frame 把 JSON 形式还原成帧。
func (j JSONFrame) Frame() (contract.Frame, error) {
	k, ok := contract.ParseKind(j.Kind)
	if !ok {
		return contract.Frame{}, fmt.Errorf("gateway: unknown kind %q", j.Kind)
	}
	f := contract.Frame{Kind: k, Seq: j.Seq, TS: j.TS, Codec: j.Codec, Data: j.Data}
	if j.Text != "" {
		f.Data = []byte(j.Text)
	}
	if k == contract.KindText && f.Codec == "" {
		f.Codec = contract.CodecText
	}
	return f, nil
}

// 二进制帧格式（大端）：
//
//	[0]      版本 = 1
//	[1]      Kind
//	[2:10]   Seq  uint64
//	[10:18]  TS   int64（微秒）
//	[18]     codec 长度 N
//	[19:19+N] codec（ASCII）
//	[19+N:]  载荷
//
// 固定头 19 字节，对 20ms 一帧的 Opus（几十字节）来说开销可接受，且无需任何解析库。
const (
	binVersion = 1
	binHeader  = 19
)

// EncodeBinary 编码一帧。
func EncodeBinary(f contract.Frame) []byte {
	b := make([]byte, binHeader+len(f.Codec)+len(f.Data))
	b[0] = binVersion
	b[1] = byte(f.Kind)
	binary.BigEndian.PutUint64(b[2:10], f.Seq)
	binary.BigEndian.PutUint64(b[10:18], uint64(f.TS))
	b[18] = byte(len(f.Codec))
	n := copy(b[binHeader:], f.Codec)
	copy(b[binHeader+n:], f.Data)
	return b
}

// DecodeBinary 解码一帧。返回的 Data 引用 b 的内存。
func DecodeBinary(b []byte) (contract.Frame, error) {
	if len(b) < binHeader || b[0] != binVersion {
		return contract.Frame{}, errors.New("gateway: bad binary frame header")
	}
	n := int(b[18])
	if len(b) < binHeader+n {
		return contract.Frame{}, errors.New("gateway: truncated binary frame")
	}
	return contract.Frame{
		Kind:  contract.Kind(b[1]),
		Seq:   binary.BigEndian.Uint64(b[2:10]),
		TS:    int64(binary.BigEndian.Uint64(b[10:18])),
		Codec: string(b[binHeader : binHeader+n]),
		Data:  b[binHeader+n:],
	}, nil
}

var upstreamStatus = map[contract.ErrorClass]int{
	contract.UpstreamFailure:       http.StatusBadGateway,
	contract.UpstreamBadRequest:    http.StatusBadRequest,
	contract.UpstreamAuth:          http.StatusUnauthorized,
	contract.UpstreamPermission:    http.StatusForbidden,
	contract.UpstreamNotFound:      http.StatusNotFound,
	contract.UpstreamContentFilter: http.StatusBadRequest,
	contract.UpstreamRateLimit:     http.StatusTooManyRequests,
}

// HTTPStatus 把引擎/会话错误映射为 HTTP 状态码。
//
// 上游错误（contract.UpstreamError）按 driver 归好的类映射：参数错 / 内容审核 400、鉴权 401、
// 无权或欠费 403、上游没有该模型 404、限流 429，上游自身故障 502。路线没有能用的候选 503。
// Deliverer 把本机名下的一条字幕流交给开会话（engine.OpenOptions.Deliver，「B 直接看 A 的字」），
// 由 node.Captions 实现。找不到这条流时返回的错误要让 errors.Is(err, contract.ErrNoStream) 成立（网关回 404）。
type Deliverer interface {
	Delivery(id string) (*contract.Delivery, error)
}

// DeliveryOf 按开会话请求里的 deliver（字幕流 ID）取出要交给 engine 的 Delivery；id 为空时返回 nil。
// d 为 nil（这台没有机器身份、没有字幕流）而请求要代送时报错，不悄悄照常调。
func DeliveryOf(d Deliverer, id string) (*contract.Delivery, error) {
	if id == "" {
		return nil, nil
	}
	if d == nil {
		return nil, errNoCaptions
	}
	return d.Delivery(id)
}

// errNoCaptions：这个入口没有字幕流（没有机器身份）。
var errNoCaptions = fmt.Errorf("%w: this node has no machine identity, can't own caption streams", contract.ErrNoDelivery)

func HTTPStatus(err error) int {
	if errors.Is(err, engine.ErrNoRoute) {
		// 路线的几个候选都不能用：里面可能夹着各种上游错误，但对调用方来说就是「暂时没路」。
		return http.StatusServiceUnavailable
	}
	var ue *contract.UpstreamError
	if errors.As(err, &ue) {
		if s, ok := upstreamStatus[ue.Class]; ok {
			return s
		}
		return http.StatusBadGateway
	}
	switch {
	case errors.Is(err, engine.ErrUnknownTenant):
		return http.StatusUnauthorized
	case errors.Is(err, engine.ErrUnknownProfile), errors.Is(err, contract.ErrNoStream):
		return http.StatusNotFound
	case errors.Is(err, engine.ErrTooManySessions):
		return http.StatusTooManyRequests
	case errors.Is(err, contract.ErrNoDelivery):
		// 422：选的 profile 在本机调、或那台不能代送；换一个经中继的 profile 再来。
		return http.StatusUnprocessableEntity
	case errors.Is(err, contract.ErrUnsupported), errors.Is(err, contract.ErrBadInput):
		return http.StatusBadRequest
	case errors.Is(err, contract.ErrThreadNotFound):
		// 409：请求本身没错，只是和服务端状态（句柄已不在）冲突；客户端用完整历史重发即可。
		return http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	default:
		return http.StatusBadGateway
	}
}
