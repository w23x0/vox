package echo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/tokenx"
)

// 假的短期令牌（contract.TokenIssuer / contract.TokenOpener），给节点之间的令牌交接做回环测试。
// 令牌是随机串，不连任何厂商，也没有谁去验它；OpenToken 只检查格式和有没有令牌。
//
// 令牌里只抄能力声明（audio、upstream、asr、tts、image、ready），不抄 delay_ms 和 usage：delay_ms 假装的是
// 「这台机器到厂商慢」，那是机器所在位置的事，不跟令牌走；用量由真正调用的一方的 echo 报。

const tokenPrefix = "echo-"

type tokenConfig struct {
	Token    string                `json:"token"`
	Audio    *contract.AudioFormat `json:"audio,omitempty"`
	Upstream string                `json:"upstream,omitempty"`
	ASR      bool                  `json:"asr,omitempty"`
	TTS      bool                  `json:"tts,omitempty"`
	Image    bool                  `json:"image,omitempty"`
	Ready    bool                  `json:"ready,omitempty"`
}

// IssueToken 签一张假令牌。
func (m model) IssueToken(_ context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	ttl := o.TTL
	if ttl <= 0 {
		ttl = contract.DefaultTokenTTL
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return contract.ShortToken{}, err
	}
	cfg, err := json.Marshal(tokenConfig{
		Token: tokenPrefix + hex.EncodeToString(b[:]), Audio: m.cfg.Audio, Upstream: m.cfg.Upstream, ASR: m.cfg.ASR, TTS: m.cfg.TTS, Image: m.cfg.Image, Ready: m.cfg.Ready,
	})
	if err != nil {
		return contract.ShortToken{}, err
	}
	return contract.ShortToken{Config: cfg, ExpiresAt: time.Now().Add(ttl)}, nil
}

// OpenToken 用假令牌打开一个 echo。认不出的字段直接报错（别的机器给的配置，不认识的不能悄悄忽略）。
func (Driver) OpenToken(raw json.RawMessage) (contract.Model, error) {
	var t tokenConfig
	if err := tokenx.Strict(raw, &t); err != nil {
		return nil, fmt.Errorf("echo: %w", err)
	}
	if !strings.HasPrefix(t.Token, tokenPrefix) || len(t.Token) == len(tokenPrefix) {
		return nil, errors.New("echo: token config: no echo token")
	}
	return open(config{Audio: t.Audio, Upstream: t.Upstream, ASR: t.ASR, TTS: t.TTS, Image: t.Image, Ready: t.Ready})
}
