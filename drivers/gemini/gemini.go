// Package gemini 对接 Google Gemini Live API（BidiGenerateContent WebSocket）。
// 不依赖 google.golang.org/genai，只用 WebSocket（理由见 ROADMAP P2 第 8 项）。
//
// **仅对照官方文档 / SDK，未真测**：我们没有 Google 密钥。协议对照 google-genai（Python）3.7.0
// （录下的握手和消息在 testdata/sdk_*.json，录制脚本 drivers/testdata/sdk_capture.py）和 ai.google.dev 的文档
// （https://ai.google.dev/api/live.md.txt、https://ai.google.dev/gemini-api/docs/live-api/live-translate.md.txt，2026-12-06 取）。
// 拿到密钥后第一件事是真跑一次，核对 live.go 顶部列的「没把握」各项，以及 errors.go 的错误归类（尤其是关闭码）。
//
// 按模型名分：
//
//	*translate*        实时翻译（gemini-4-live-translate 等）：Live API，generationConfig.translationConfig，只收音频
//	*transcribe*live*  实时转写（gemini-transcribe-live-1 等）：Live API，只开 inputAudioTranscription，只收音频（见 transcribe.go）
//	*transcribe*       整段转写（gemini-transcribe-1 等）：Interactions API（POST /{api_version}/interactions），Unary（见 interactions.go）
//	其他               实时对话（gemini-3.1-flash-live-preview、gemini-4-live 等）：Live API
//
// profile 配置：
//
//	{"model": "gemini-3.1-flash-live-preview", "endpoint": "https://generativelanguage.googleapis.com",
//	 "api_version": "v1beta", "api_key_env": "GEMINI_API_KEY"}
//
// model 必填。endpoint 缺省读环境变量 VOX_GEMINI_ENDPOINT，再缺省为 Gemini API 的官方地址；官方地址只取协议和主机，
// 别的主机（挂在路径前缀下的反代，如 https://proxy.example.com/gemini）保留路径前缀，协议路径接在后面。只支持 Gemini API（API key），
// 不支持 Vertex AI。密钥的取法和 dashscope 一样：api_key_env 指定环境变量名，缺省依次找 GEMINI_API_KEY、GOOGLE_API_KEY
// （和 google-genai 读的环境变量相同）；api_key 只供进程内嵌入，配置文件里别写明文。
package gemini

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/w23x0/Vox/contract"
)

const (
	defaultEndpoint   = "https://generativelanguage.googleapis.com"
	defaultAPIVersion = "v1beta" // 官方文档的 WebSocket 地址和 google-genai 的缺省都是 v1beta
	vendor            = "gemini"
)

func init() { contract.Register("gemini", Driver{}) }

// Driver 是 Gemini Live driver。
type Driver struct{}

type config struct {
	Model      string `json:"model"`
	Endpoint   string `json:"endpoint"`
	APIVersion string `json:"api_version"`
	APIKeyEnv  string `json:"api_key_env"`
	APIKey     string `json:"api_key"`
	// Translate 强制按翻译模型处理；不给时按模型名里有没有 translate 判断。
	Translate *bool `json:"translate"`
}

// upstream 返回模型目录里的引用。目录里 Gemini API 的服务商叫 google。
func (c config) upstream() string { return "google/" + c.Model }

// Open 解析配置并检查密钥是否存在（只检查有无，不读出来打印）。
func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("gemini: bad config: %w", err)
		}
	}
	c.Model = strings.TrimPrefix(c.Model, "models/")
	if c.Model == "" {
		return nil, fmt.Errorf("gemini: config.model is required (e.g. gemini-3.1-flash-live-preview, gemini-4-live-translate)")
	}
	if c.Endpoint == "" {
		c.Endpoint = os.Getenv("VOX_GEMINI_ENDPOINT")
	}
	if c.Endpoint == "" {
		c.Endpoint = defaultEndpoint
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("gemini: endpoint %q must look like https://host[/path]", c.Endpoint)
	}
	if strings.EqualFold(u.Hostname(), "generativelanguage.googleapis.com") {
		c.Endpoint = u.Scheme + "://" + u.Host // 官方地址照旧只取协议和主机
	} else {
		c.Endpoint = strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/") // 反代：保留路径前缀
	}
	if c.APIVersion == "" {
		c.APIVersion = defaultAPIVersion
	}

	key := c.APIKey
	if key == "" {
		envs := []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}
		if c.APIKeyEnv != "" {
			envs = []string{c.APIKeyEnv}
		}
		for _, e := range envs {
			if key = os.Getenv(e); key != "" {
				break
			}
		}
		if key == "" {
			return nil, fmt.Errorf("gemini: env %s is not set", strings.Join(envs, " / "))
		}
	}
	c.APIKey = "" // 密钥只留在 model 的 key 字段一处

	translate := strings.Contains(c.Model, "translate")
	if c.Translate != nil {
		translate = *c.Translate
	}
	if !translate && strings.Contains(c.Model, "transcribe") {
		if !strings.Contains(c.Model, "live") {
			return newBatchModel(c, key), nil
		}
		return &liveModel{cfg: c, key: key, transcribe: true}, nil
	}
	return &liveModel{cfg: c, key: key, translate: translate}, nil
}
