package gemini

// 短期令牌（contract.TokenIssuer / TokenOpener）：Live API ephemeral tokens。**仅对照文档 / SDK，未真测。**
//
// 出处（2026-12-10 取）：
//   - https://ai.google.dev/gemini-api/docs/ephemeral-tokens.md.txt：POST /v1beta/auth_tokens（x-goog-api-key 头），
//     body {"uses": 1, "expireTime": …, "newSessionExpireTime": …, "bidiGenerateContentSetup": {…}}；
//     缺省 1 分钟内要开始会话（newSessionExpireTime），30 分钟内能在这条连接上发消息（expireTime）；
//     令牌只能用于 Live API，「当成 API key 用」。
//   - https://ai.google.dev/api/live.md.txt「Ephemeral authentication tokens」：令牌配
//     GenerativeService.BidiGenerateContentConstrained，放进 access_token 查询参数，或请求头 Authorization: Token <令牌>。
//   - google-genai tokens.py（_convert_bidi_setup_to_token_setup）：bidiGenerateContentSetup 里给了的字段加 fieldMask
//     就只锁这些字段（lock_additional_fields=[] 的写法），其余字段客户端照常在 setup 里给；
//     live.py：api_key 以 auth_tokens/ 开头时连 BidiGenerateContentConstrained，发 Authorization: Token <令牌>。
//   - 响应是 AuthToken，令牌在 name 字段（"auth_tokens/…"，文档：pass the value under token.name）。
//
// 我们签的令牌：uses = 1（每次连都要新的一张），newSessionExpireTime = 现在 + TTL，
// expireTime = 现在 + 30 分钟（文档缺省，也是这条连接能发消息的期限；超过后会话会被断，由调用方重连、再要一张令牌），
// 只锁模型（bidiGenerateContentSetup.model + fieldMask "model"），别的 setup 字段照旧由 driver 发。
//
// 没把握的地方：
//   - SDK 还在提示令牌「只在 v1alpha」，而文档已改成 v1beta；我们签令牌和连接都用 profile 的 api_version（缺省 v1beta）。
//   - fieldMask 只写 "model" 时服务端是否照 SDK 注释那样只锁模型，没真测。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/tokenx"
)

const (
	tokenMinTTL   = 10 * time.Second
	tokenMaxTTL   = 30 * time.Minute
	tokenLifetime = 30 * time.Minute // expireTime：这条连接能发消息的期限（文档缺省）
	tokenPrefix   = "auth_tokens/"
)

// tokenConfig 是交给别的机器的令牌配置（ShortToken.Config）。
type tokenConfig struct {
	Model      string `json:"model"`
	Endpoint   string `json:"endpoint"`
	APIVersion string `json:"api_version"`
	Translate  bool   `json:"translate"`
	Transcribe bool   `json:"transcribe,omitempty"`
	Token      string `json:"token"`
}

func (m *liveModel) IssueToken(ctx context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	if m.key == "" {
		return contract.ShortToken{}, fmt.Errorf("%w: gemini: %s has no API key to issue a token with", contract.ErrNoToken, m.cfg.Model)
	}
	ttl := tokenx.TTL(o, tokenMinTTL, tokenMaxTTL)
	now := time.Now().UTC()
	start := now.Add(ttl)
	body := map[string]any{
		"uses":                     1,
		"expireTime":               now.Add(max(tokenLifetime, ttl)).Format(time.RFC3339),
		"newSessionExpireTime":     start.Format(time.RFC3339),
		"bidiGenerateContentSetup": map[string]any{"model": "models/" + m.cfg.Model},
		"fieldMask":                "model",
	}
	url := m.cfg.Endpoint + "/" + m.cfg.APIVersion + "/auth_tokens"
	status, resp, err := tokenx.Post(ctx, url, http.Header{"X-Goog-Api-Key": {m.key}}, body)
	if err != nil {
		return contract.ShortToken{}, fmt.Errorf("gemini: auth token: %w", err)
	}
	if status != 200 {
		return contract.ShortToken{}, fmt.Errorf("gemini: auth token: %w", bodyError(status, resp))
	}
	var r struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp, &r); err != nil || !strings.HasPrefix(r.Name, tokenPrefix) {
		return contract.ShortToken{}, fmt.Errorf("gemini: auth token: unexpected response %.200q", resp)
	}
	b, err := json.Marshal(tokenConfig{Model: m.cfg.Model, Endpoint: m.cfg.Endpoint, APIVersion: m.cfg.APIVersion, Translate: m.translate, Transcribe: m.transcribe, Token: r.Name})
	if err != nil {
		return contract.ShortToken{}, err
	}
	return contract.ShortToken{Config: b, ExpiresAt: start}, nil
}

// OpenToken 用别的机器给的短期令牌打开 Live 模型。不读任何环境变量。
func (Driver) OpenToken(raw json.RawMessage) (contract.Model, error) {
	var tc tokenConfig
	if err := tokenx.Strict(raw, &tc); err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	if tc.Model == "" || !strings.HasPrefix(tc.Token, tokenPrefix) {
		return nil, fmt.Errorf("gemini: token config needs model and an auth_tokens/… token")
	}
	u, err := tokenx.Endpoint(tc.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	if tc.APIVersion == "" {
		tc.APIVersion = defaultAPIVersion
	}
	c := config{Model: tc.Model, Endpoint: strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/"), APIVersion: tc.APIVersion}
	if tc.Translate && tc.Transcribe {
		return nil, fmt.Errorf("gemini: token config cannot be both translate and transcribe")
	}
	return &liveModel{cfg: c, translate: tc.Translate, transcribe: tc.Transcribe, token: tc.Token}, nil
}

// 代译只开放独立的翻译模型，使用上面的单次、锁模型的 Live 令牌。
// 令牌本身是厂商的不透明字符串，最终由厂商核验。仅按文档和本地模拟上游验证。
func translationModel(t contract.TranslationTarget) (*liveModel, error) {
	if t.Driver != "gemini" || !strings.Contains(t.Model, "-live-translate") || strings.ContainsAny(t.Model, "/\\?# \t\r\n") || (t.APIVersion != "v1beta" && t.APIVersion != "v1alpha") {
		return nil, contract.ErrNoToken
	}
	if _, err := tokenx.Endpoint(t.Endpoint); err != nil {
		return nil, contract.ErrNoToken
	}
	return &liveModel{cfg: config{Model: t.Model, Endpoint: t.Endpoint, APIVersion: t.APIVersion}, translate: true}, nil
}
func (Driver) TranslationSpec(t contract.TranslationTarget) (contract.Spec, error) {
	m, err := translationModel(t)
	if err != nil {
		return contract.Spec{}, err
	}
	return m.Spec(), nil
}

func validGrant(s string) bool {
	if !strings.HasPrefix(s, tokenPrefix) || len(s) <= len(tokenPrefix) || len(s) > 8192 {
		return false
	}
	for i := range s {
		if s[i] < 33 || s[i] > 126 {
			return false
		}
	}
	return true
}

func (Driver) ExportTranslationToken(t contract.TranslationTarget, raw json.RawMessage) (string, error) {
	if _, err := translationModel(t); err != nil {
		return "", err
	}
	var c tokenConfig
	if tokenx.Strict(raw, &c) != nil || !c.Translate || c.Transcribe || c.Model != t.Model || c.Endpoint != t.Endpoint || c.APIVersion != t.APIVersion || !validGrant(c.Token) {
		return "", contract.ErrNoToken
	}
	return c.Token, nil
}

func (Driver) ImportTranslationToken(t contract.TranslationTarget, token string) (contract.Model, error) {
	m, err := translationModel(t)
	if err != nil || !validGrant(token) {
		return nil, contract.ErrNoToken
	}
	m.token = token
	return m, nil
}
