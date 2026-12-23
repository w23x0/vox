package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 服务处理一份上传时的握手。服务说明它要的声音格式，用户自己付费时再附上令牌的用途限制。

// UploadOffer 是 Processor 握手时回的内容。
type UploadOffer struct {
	Audio  contract.AudioFormat        `json:"audio"`
	Target *contract.TranslationTarget `json:"target,omitempty"` // 只在用户自己付费时有
}

// UploadGrant 是用户交给服务的受限令牌。绝不携带可指定 URL、环境变量或密钥来源的配置。
type UploadGrant struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ReadUploadGrant 供 Processor 严格解析对方发来的令牌。
func ReadUploadGrant(raw json.RawMessage) (UploadGrant, error) {
	var g UploadGrant
	if len(raw) > 16<<10 || strict(raw, &g) != nil || !validExpiry(g.ExpiresAt) {
		return UploadGrant{}, stream.ErrForbidden
	}
	return g, nil
}

func validExpiry(t time.Time) bool {
	left := time.Until(t)
	return left > 0 && left <= contract.DefaultTokenTTL+5*time.Second
}

// authorize 核对服务要的格式和说好的一致。验过服务身份以后才签发、发送令牌。
func authorize(ctx context.Context, tc *node.TalkConn, raw json.RawMessage, key outKey, own engine.ProfileBinding) error {
	var w UploadOffer
	if strict(raw, &w) != nil || w.Audio.Codec != contract.CodecPCM16 || w.Audio.Channels != 1 || w.Audio.Rate != key.rate ||
		(w.Target != nil) != (key.process.Payment == routing.Delegated) {
		return node.ErrBadRequest
	}
	if w.Target == nil {
		return nil
	}
	target := *w.Target
	d, err := target.Delegator()
	if err != nil {
		return stream.ErrForbidden
	}
	info := own.Info()
	if !own.Valid() || info.Driver != target.Driver || info.Spec == nil {
		return stream.ErrForbidden
	}
	spec, err := d.TranslationSpec(target)
	if err != nil || spec.Upstream != info.Spec.Upstream {
		return stream.ErrForbidden
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tok, err := own.IssueToken(ctx, contract.TokenOptions{TTL: contract.DefaultTokenTTL})
	if err != nil || tok.Driver != target.Driver || !validExpiry(tok.ExpiresAt) {
		return errors.New("厂商未签发可用的受限翻译令牌")
	}
	value, err := d.ExportTranslationToken(target, tok.Config)
	if err != nil || !own.Valid() {
		return stream.ErrForbidden
	}
	if err := tc.SendJSON(ctx, UploadGrant{Token: value, ExpiresAt: tok.ExpiresAt}); err != nil {
		return err
	}
	m, err := tc.Recv(ctx)
	switch {
	case err != nil:
		return err
	case m.Done && m.Err != nil:
		return m.Err
	case string(m.JSON) != `"ready"`:
		return node.ErrBadRequest
	}
	return nil
}
