package captiongw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// Link 是字幕中继的一端。先接收方订阅，再由发送方接入。两端都要读到结束或调用 Close。
type Link struct {
	conn   *node.TalkConn
	route  Route
	sender bool
	server string // 通过节点握手验证的对端身份
}

// Open 使用服务端签给本机的凭证连接。失败时关闭 conn。
func Open(ctx context.Context, conn stream.Conn, o node.DialOptions) (*Link, error) {
	r, err := AuthorizedRoute(o)
	if err != nil {
		conn.Close()
		return nil, err
	}
	call, err := node.Open(ctx, conn, o, node.Request{Op: node.OpCaption})
	if err != nil {
		return nil, err
	}
	tok, _ := stream.ParseToken(o.Token)
	return &Link{conn: call.Talk(), route: r, sender: o.Identity.ID() == r.From, server: stream.EncodeID(tok.Addr().Owner)}, nil
}

// AuthorizedRoute 在连接前核对本机的字幕范围和方向。
func AuthorizedRoute(o node.DialOptions) (Route, error) {
	if o.Identity == nil {
		return Route{}, stream.ErrHolderMissing
	}
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		return Route{}, err
	}
	g, err := tok.Verify(tok.Addr(), stream.RightCaption, stream.VerifyOptions{})
	if err != nil {
		return Route{}, err
	}
	return routeFor(g, o.Identity.ID())
}

func (l *Link) Route() Route { return l.route }
func (l *Link) Sender() bool { return l.sender }
func (l *Link) Close() error { return l.conn.Close() }

var errCaption = errors.New("字幕中继只接受有语句 ID 的译文快照")

// Decode 只解析单条译文，拒绝附带其他内容。客户端和服务端各检查一次。
func Decode(data []byte) (contract.Caption, error) {
	c, err := decodeCaption(data)
	if err != nil || c.Role != contract.CaptionTarget {
		return contract.Caption{}, errCaption
	}
	return c, nil
}

func decodeCaption(data []byte) (contract.Caption, error) {
	var c contract.Caption
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !utf8.Valid(data) || d.Decode(&c) != nil || len(bytes.TrimSpace(data[d.InputOffset():])) != 0 || strings.TrimSpace(c.ID) == "" {
		return contract.Caption{}, errCaption
	}
	return c, nil
}

func decodeFrame(f *contract.Frame) (contract.Caption, error) {
	if f == nil || f.Kind != contract.KindText || f.Codec != contract.CodecCaption {
		return contract.Caption{}, errCaption
	}
	return Decode(f.Data)
}

// Send 发送同一句的预览或定稿。拒绝原文，不会把它发上网络。
func (l *Link) Send(ctx context.Context, c contract.Caption) error {
	if !l.sender {
		return stream.ErrForbidden
	}
	if c.Role != contract.CaptionTarget || strings.TrimSpace(c.ID) == "" {
		return errCaption
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return l.conn.SendFrame(ctx, contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: b})
}

// Forward 从本机翻译会话的独立订阅里取译文，其余内容留在本机。
// 订阅要在模型 Start 前建好。返回时退订，不关闭模型或其他订阅，调用方决定何时 End。
func (l *Link) Forward(ctx context.Context, sub *hub.Subscription) error {
	defer sub.Close()
	if !l.sender {
		return stream.ErrForbidden
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-sub.C():
			if !ok {
				return sub.Err()
			}
			if f.Kind != contract.KindText || f.Codec != contract.CodecCaption {
				continue
			}
			c, err := decodeCaption(f.Data)
			if err != nil {
				return err
			}
			if c.Role == contract.CaptionSource {
				continue
			}
			if err := l.Send(ctx, c); err != nil {
				return err
			}
		}
	}
}

// End 发送方结束输入，继续用 Recv 等服务端确认已转发，避免丢掉最后一句。
func (l *Link) End(ctx context.Context) error {
	if !l.sender {
		return stream.ErrForbidden
	}
	return l.conn.SendEnd(ctx)
}

// Recv 接收一条快照或结束原因。发送方也可以用它等断线、撤权或正常结束（io.EOF）。
// 一次只能有一个 Recv，可与 Send 并发。
func (l *Link) Recv(ctx context.Context) (contract.Caption, error) {
	m, err := l.conn.Recv(ctx)
	if err != nil {
		return contract.Caption{}, err
	}
	if m.Done {
		if m.Err != nil {
			return contract.Caption{}, m.Err
		}
		return contract.Caption{}, io.EOF
	}
	if l.sender {
		return contract.Caption{}, node.ErrBadRequest
	}
	return decodeFrame(m.Frame)
}
