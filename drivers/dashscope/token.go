package dashscope

// 短期令牌（contract.TokenIssuer / TokenOpener）：百炼「临时 API Key」。**仅对照文档，未真测。**
//
// 出处：百炼文档「生成临时 API Key」（https://help.aliyun.com/zh/model-studio/generate-temporary-api-key，
// 2026-10 版，2026-12-10 取）：
//
//	POST {地域根地址}/api/v1/tokens?expire_in_seconds=N    Authorization: Bearer <永久 API Key>
//	→ {"token": "st-****", "expires_at": <unix 秒>}
//	错误体同其他接口：{"code": "InvalidApiKey", "message": …, "request_id": …}
//
// 有效期缺省 60 秒，可设 1–1800 秒；临时 Key 继承生成它的永久 Key 的全部权限（不能只限一个模型），到期自动失效，
// 不能提前删除。用法和永久 Key 一样（Authorization: Bearer st-…）。
//
// 这里只为实时翻译（livetranslate）实现。此 Key 范围过宽，不能用于协作服务的用户委托。
//
// 没核实的地方：
//   - **实时翻译的 WebSocket（/api-ws/v1/realtime）收不收临时 Key，文档没写**。我们按「和永久 Key 一样用」做，
//     账号能用后第一件事是核实。
//   - 连上之后临时 Key 到期，已开的会话断不断，文档没写。
//   - endpoint 为 auto 时按地域依次试签（鉴权失败换下一个地域，见 region.go），签成的那个地域的地址写进令牌配置，
//     对方就连同一个地域。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/drivers/internal/tokenx"
)

const (
	tempKeyMinTTL = time.Second
	tempKeyMaxTTL = 1800 * time.Second
	tempKeyPrefix = "st-"
)

// tokenConfig 是交给别的机器的令牌配置（ShortToken.Config）。
type tokenConfig struct {
	Model    string `json:"model"`
	Endpoint string `json:"endpoint"` // 签成令牌的那个地域的根地址
	Token    string `json:"token"`
}

func (m *liveModel) IssueToken(ctx context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	ttl := tokenx.TTL(o, tempKeyMinTTL, tempKeyMaxTTL)
	var tok string
	var exp int64
	var used string
	err := m.cfg.reg.try(func(endpoint string) error {
		url := endpoint + "/api/v1/tokens?expire_in_seconds=" + strconv.Itoa(int(ttl/time.Second))
		status, body, err := tokenx.Post(ctx, url, http.Header{"Authorization": {"Bearer " + m.key}}, nil)
		if err != nil {
			return fmt.Errorf("dashscope: temporary key: %w", err)
		}
		if status != 200 {
			return fmt.Errorf("dashscope: temporary key: %w", httpError(status, body))
		}
		var r struct {
			Token     string `json:"token"`
			ExpiresAt int64  `json:"expires_at"`
		}
		if err := json.Unmarshal(body, &r); err != nil || !strings.HasPrefix(r.Token, tempKeyPrefix) {
			return fmt.Errorf("dashscope: temporary key: unexpected response %.200q", body)
		}
		tok, exp, used = r.Token, r.ExpiresAt, endpoint
		return nil
	})
	if err != nil {
		return contract.ShortToken{}, err
	}
	b, err := json.Marshal(tokenConfig{Model: m.cfg.Model, Endpoint: used, Token: tok})
	if err != nil {
		return contract.ShortToken{}, err
	}
	expires := time.Unix(exp, 0)
	if exp == 0 {
		expires = time.Now().Add(ttl)
	}
	return contract.ShortToken{Config: b, ExpiresAt: expires}, nil
}

// OpenToken 用别的机器给的临时 Key 打开实时翻译模型。不读任何环境变量。
func (Driver) OpenToken(raw json.RawMessage) (contract.Model, error) {
	var tc tokenConfig
	if err := tokenx.Strict(raw, &tc); err != nil {
		return nil, fmt.Errorf("dashscope: %w", err)
	}
	if !strings.Contains(tc.Model, "-livetranslate-") {
		return nil, fmt.Errorf("dashscope: token config: only livetranslate models take a temporary key here, got %q", tc.Model)
	}
	if !strings.HasPrefix(tc.Token, tempKeyPrefix) {
		return nil, fmt.Errorf("dashscope: token config needs an st-… temporary key")
	}
	u, err := tokenx.Endpoint(tc.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("dashscope: %w", err)
	}
	c := config{Model: tc.Model, Endpoint: rootOf(u)}
	c.reg = fixedRegion(c.Endpoint)
	return newLiveModel(c, tc.Token)
}
