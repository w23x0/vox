// Package tokenx 是几个 driver 签 / 用短期令牌（contract.TokenIssuer / TokenOpener）时共用的小工具。
package tokenx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
)

// Endpoint 检查别的机器在令牌配置里给的地址。只收 https；http 只收本机回环地址（本机测试、本机反代）。
// 不收局域网的 http 地址：对方能借此让本机去连它指定的内网服务。
func Endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("token config: endpoint %q must look like https://host[/path]", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !loopback(u.Hostname()) {
			return nil, fmt.Errorf("token config: endpoint %q: plain http is only accepted for loopback addresses", raw)
		}
	default:
		return nil, fmt.Errorf("token config: endpoint %q must be https", raw)
	}
	return u, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// TTL 把 o.TTL 夹到 [lo, hi]；0 用 contract.DefaultTokenTTL。
func TTL(o contract.TokenOptions, lo, hi time.Duration) time.Duration {
	d := o.TTL
	if d <= 0 {
		d = contract.DefaultTokenTTL
	}
	return min(max(d, lo), hi)
}

// maxBody 是签令牌响应的读上限：响应只是一个令牌加几项会话配置。
const maxBody = 64 << 10

// Post 发一个 JSON POST，返回状态码和响应体（最多 64 KiB）。body 为 nil 时不带请求体。
func Post(ctx context.Context, url string, hdr http.Header, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, rd)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, b, err
}

// Strict 解析别的机器给的令牌配置：认不出的字段直接报错，不悄悄忽略（比如有人塞了 api_key_env）。
func Strict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("token config: %w", err)
	}
	return nil
}
