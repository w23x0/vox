package openai

// 短期令牌（contract.TokenIssuer / TokenOpener）：Realtime client secrets。**仅对照 SDK / 文档，未真测。**
//
// 出处：openai-python 3.65.0
//   - resources/realtime/client_secrets.py：POST /realtime/client_secrets（实时对话），
//     body {"expires_after": {"anchor": "created_at", "seconds": N}, "session": {"type": "realtime", "model": …}}；
//   - resources/realtime/translations/client_secrets.py：POST /realtime/translations/client_secrets（实时翻译），
//     body {"session": {"model": …}, "expires_after": {…}}，session 必填；
//   - 响应（types/realtime/client_secret_create_response.py、realtime_translation_client_secret_create_response.py）：
//     {"value": "ek_…", "expires_at": <unix 秒>, "session": {…}}。
//
// SDK 文档：client secret 是给客户端用的短期令牌，「用它开会话」的期限是 seconds（10–7200，缺省 600），
// 会话开始后到期也不断；期限内可以开多个会话。拿到的人把它当 API key 用：连 WebSocket 时发
// Authorization: Bearer ek_…（SDK 用 api_key 的地方原样换成它），之后的 session.update 和用长期密钥时一样。
//
// 没把握的地方：
//   - 服务器端（非浏览器）WebSocket 用 Bearer ek_… 连 /v1/realtime/translations：SDK 和文档都没有反例，但没真连过。
//   - 令牌里只绑了模型（session.model），其余会话配置照旧由连上之后的 session.update 给。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/tokenx"
)

// client secret 能用来开会话的时间范围（SDK：10–7200 秒）。
const (
	secretMinTTL = 10 * time.Second
	secretMaxTTL = 2 * time.Hour
)

// tokenConfig 是交给别的机器的令牌配置（ShortToken.Config）。
type tokenConfig struct {
	Model              string `json:"model"`
	Endpoint           string `json:"endpoint"`
	API                string `json:"api"` // realtime / translation
	TranscriptionModel string `json:"transcription_model,omitempty"`
	ClientSecret       string `json:"client_secret"`
}

func (m *translationModel) IssueToken(ctx context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	return issueSecret(ctx, m.cfg, m.key, apiTranslation, o)
}

func (m *realtimeModel) IssueToken(ctx context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	return issueSecret(ctx, m.cfg, m.key, apiRealtime, o)
}

func issueSecret(ctx context.Context, c config, key, api string, o contract.TokenOptions) (contract.ShortToken, error) {
	if key == "" {
		return contract.ShortToken{}, fmt.Errorf("%w: openai: %s has no API key to issue a client secret with", contract.ErrNoToken, c.Model)
	}
	ttl := tokenx.TTL(o, secretMinTTL, secretMaxTTL)
	expires := map[string]any{"anchor": "created_at", "seconds": int(ttl / time.Second)}
	path := "/realtime/client_secrets"
	session := map[string]any{"type": "realtime", "model": c.Model}
	if api == apiTranslation {
		path = "/realtime/translations/client_secrets"
		session = map[string]any{"model": c.Model}
	}
	status, body, err := tokenx.Post(ctx, c.Endpoint+path, authHeader(key), map[string]any{"expires_after": expires, "session": session})
	if err != nil {
		return contract.ShortToken{}, fmt.Errorf("openai: client secret: %w", err)
	}
	if status != 200 {
		return contract.ShortToken{}, fmt.Errorf("openai: client secret: %w", httpError(status, body))
	}
	var r struct {
		Value     string `json:"value"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Value == "" {
		return contract.ShortToken{}, fmt.Errorf("openai: client secret: unexpected response %.200q", body)
	}
	tc := tokenConfig{Model: c.Model, Endpoint: c.Endpoint, API: api, TranscriptionModel: c.TranscriptionModel, ClientSecret: r.Value}
	b, err := json.Marshal(tc)
	if err != nil {
		return contract.ShortToken{}, err
	}
	exp := time.Unix(r.ExpiresAt, 0)
	if r.ExpiresAt == 0 {
		exp = time.Now().Add(ttl)
	}
	return contract.ShortToken{Config: b, ExpiresAt: exp}, nil
}

// OpenToken 用别的机器给的 client secret 打开实时对话 / 实时翻译模型。不读任何环境变量。
func (Driver) OpenToken(raw json.RawMessage) (contract.Model, error) {
	var tc tokenConfig
	if err := tokenx.Strict(raw, &tc); err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	if tc.Model == "" || tc.ClientSecret == "" {
		return nil, fmt.Errorf("openai: token config needs model and client_secret")
	}
	u, err := tokenx.Endpoint(tc.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	c := config{Model: tc.Model, Endpoint: strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/"), API: tc.API, TranscriptionModel: tc.TranscriptionModel}
	switch tc.API {
	case apiTranslation:
		if c.TranscriptionModel == "" {
			c.TranscriptionModel = "gpt-realtime-whisper"
		}
		return &translationModel{cfg: c, key: tc.ClientSecret}, nil
	case apiRealtime:
		return &realtimeModel{cfg: c, key: tc.ClientSecret}, nil
	}
	return nil, fmt.Errorf("openai: token config: api must be realtime or translation, got %q", tc.API)
}
