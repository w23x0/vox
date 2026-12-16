package captiongw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

type offer struct {
	Translation Translation                 `json:"translation"`
	Audio       contract.AudioFormat        `json:"audio"`
	Target      *contract.TranslationTarget `json:"target,omitempty"`
}

// grantMessage 中绝不携带可指定 URL、环境变量或密钥来源的 driver 配置。
type grantMessage struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func strictJSON(raw []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

// TranslationOptions 必须由发声端同意发送原声，并核对批准的接收人、模型及付费方。
// 仅使用受限用户额度时填写本机的 Tenant、Profile。不会发送本机配置。
type TranslationOptions struct {
	AllowVoice bool
	Expected   Translation
	Tenant     *engine.Tenant
	Profile    string
}

// TranslationLink 向已认证的代译服务发原声。只有字幕接收方能收到译文。
type TranslationLink struct {
	conn  *node.TalkConn
	audio contract.AudioFormat
}

// AuthorizedTranslation 解析本机可用的代译范围，供客户端显示和校验。
func AuthorizedTranslation(o node.DialOptions) (Translation, error) {
	if o.Identity == nil {
		return Translation{}, stream.ErrHolderMissing
	}
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		return Translation{}, err
	}
	if !tok.Sealed() {
		return Translation{}, stream.ErrForbidden
	}
	g, err := tok.Verify(tok.Addr(), stream.RightTranslate, stream.VerifyOptions{})
	if err != nil {
		return Translation{}, err
	}
	if len(g.IDs) != 1 || !time.Now().Before(g.NotAfter) {
		return Translation{}, stream.ErrForbidden
	}
	return translationFor(g, o.Identity.ID())
}

// OpenTranslation 在验证服务端证明之前不签、不发送厂商令牌。底层连接需保密
// （跨机使用 wss 或经过认证的 WebRTC）。失败时关闭 conn。
func OpenTranslation(ctx context.Context, conn stream.Conn, o node.DialOptions, opt TranslationOptions) (*TranslationLink, error) {
	binding, err := opt.authorize(o)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return openModelLink(ctx, conn, o, opt.Expected, binding, node.OpTranslate)
}

func (opt TranslationOptions) authorize(o node.DialOptions) (engine.ProfileBinding, error) {
	tr, err := AuthorizedTranslation(o)
	if err != nil {
		return engine.ProfileBinding{}, err
	}
	if tr != opt.Expected || !opt.AllowVoice {
		return engine.ProfileBinding{}, stream.ErrForbidden
	}
	return bindPayment(tr.Payment, opt.Tenant, opt.Profile)
}

// 在发起网络调用前固定额度。握手只核对受限令牌的用途，不能按名称改选本机模型。
func bindPayment(payment routing.Payment, tenant *engine.Tenant, profile string) (engine.ProfileBinding, error) {
	switch payment {
	case routing.Service:
		if tenant == nil && profile == "" {
			return engine.ProfileBinding{}, nil
		}
	case routing.Delegated:
		if tenant != nil && profile != "" {
			if binding, ok := tenant.BindProfile(profile); ok {
				return binding, nil
			}
		}
	}
	return engine.ProfileBinding{}, stream.ErrForbidden
}

func openModelLink(ctx context.Context, conn stream.Conn, o node.DialOptions, tr Translation, binding engine.ProfileBinding, op string) (*TranslationLink, error) {
	call, err := node.Open(ctx, conn, o, node.Request{Op: op})
	if err != nil {
		return nil, err
	}
	tc := call.Talk()
	var w offer
	if !strictJSON(call.Welcome.Talk, &w) || w.Translation != tr || !validAudio(&w.Audio) || (w.Target != nil) != (tr.Payment == routing.Delegated) {
		tc.Close()
		return nil, node.ErrBadRequest
	}
	if w.Target != nil {
		if err := sendGrant(ctx, tc, binding, *w.Target); err != nil {
			tc.Close()
			return nil, err
		}
	}
	return &TranslationLink{conn: tc, audio: w.Audio}, nil
}

func sendGrant(ctx context.Context, tc *node.TalkConn, binding engine.ProfileBinding, target contract.TranslationTarget) error {
	d, err := target.Delegator()
	if err != nil {
		return stream.ErrForbidden
	}
	pi := binding.Info()
	if !binding.Valid() || pi.Driver != target.Driver || pi.Spec == nil {
		return stream.ErrForbidden
	}
	spec, err := d.TranslationSpec(target)
	if err != nil || spec.Upstream != pi.Spec.Upstream || !compatible(*pi.Spec) {
		return stream.ErrForbidden
	}
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tok, err := binding.IssueToken(wait, contract.TokenOptions{TTL: contract.DefaultTokenTTL})
	if err != nil || tok.Driver != target.Driver || !validExpiry(tok.ExpiresAt) {
		return errors.New("厂商未签发可用的受限翻译令牌")
	}
	value, err := d.ExportTranslationToken(target, tok.Config)
	if err != nil || !binding.Valid() {
		return stream.ErrForbidden
	}
	if err = tc.SendJSON(wait, grantMessage{Token: value, ExpiresAt: tok.ExpiresAt}); err != nil {
		return err
	}
	m, err := tc.Recv(wait)
	if err != nil {
		return err
	}
	if m.Done && m.Err != nil {
		return m.Err
	}
	if string(m.JSON) != `"ready"` {
		return node.ErrBadRequest
	}
	return nil
}

func validExpiry(t time.Time) bool {
	left := time.Until(t)
	return left > 0 && left <= contract.DefaultTokenTTL+5*time.Second
}

func (l *TranslationLink) AudioIn() contract.AudioFormat { return l.audio }
func (l *TranslationLink) Close() error                  { return l.conn.Close() }
func (l *TranslationLink) End(ctx context.Context) error { return l.conn.SendEnd(ctx) }

func validPCM(data []byte, rate int) bool {
	return len(data) > 0 && len(data)%2 == 0 && len(data) <= min(2*rate, stream.MaxMessage-128)
}

// Send 只接受与 AudioIn 一致的 PCM16 小端单声道数据，每帧最多一秒并受节点帧上限约束。
func (l *TranslationLink) Send(ctx context.Context, pcm []byte) error {
	if !validPCM(pcm, l.audio.Rate) {
		return contract.ErrBadInput
	}
	return l.conn.SendFrame(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: pcm})
}

// Wait 返回结束原因和上游报告的用量（可能缺失）。可以与 Send 并行，调用一次。
func (l *TranslationLink) Wait(ctx context.Context) (*contract.Usage, error) {
	m, err := l.conn.Recv(ctx)
	if err != nil {
		return nil, err
	}
	if !m.Done {
		return nil, node.ErrBadRequest
	}
	return m.Usage, m.Err
}
