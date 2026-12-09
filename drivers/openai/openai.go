// Package openai 对接 OpenAI。不依赖 openai-go，只用 net/http 和 WebSocket（理由见 ROADMAP P2 第 8 项）。
//
// **仅对照官方文档 / SDK，未真测**：我们没有 OpenAI 密钥。协议对照 openai-python 3.65.0（录下的握手和消息在
// testdata/sdk_*.json，录制脚本 drivers/testdata/sdk_capture.py）和 developers.openai.com 的 API 参考里的事件样例。
// 拿到密钥后第一件事是真跑一次，核对本文件和 translation.go / realtime.go 顶部列的「没把握」各项，以及 errors.go 的错误归类。
//
// 同一个 driver 按模型名分流到三种协议（可用配置 api 强制指定）：
//
//	*translate*   实时翻译，WebSocket /v1/realtime/translations，Duplex（translation.go）
//	*realtime*    实时对话（GA 版），WebSocket /v1/realtime，Duplex（realtime.go）
//	其他          Chat Completions，Unary / SSE 流式（chat.go）
//
// profile 配置：
//
//	{"model": "gpt-realtime-translate", "endpoint": "https://api.openai.com/v1", "api_key_env": "OPENAI_API_KEY",
//	 "api": "translation", "transcription_model": "gpt-realtime-whisper"}
//
// model 必填。endpoint 是 API 根地址（含 /v1，和官方 SDK 的 base_url 同义），缺省读环境变量 VOX_OPENAI_ENDPOINT，
// 再缺省为 https://api.openai.com/v1。密钥的取法和 dashscope 一样：api_key_env 指定环境变量名（缺省 OPENAI_API_KEY），
// api_key 只供进程内嵌入（桌面 App 从钥匙串取出后传入），配置文件里别写明文。
//
// endpoint 不是官方地址（主机不是 api.openai.com，例如本机 Ollama / vLLM / 自建兼容服务）时：
//   - 不读缺省的 OPENAI_API_KEY（免得把 OpenAI 的密钥发给第三方）；要密钥就显式写 api_key_env 或 api_key，
//     都没写就不发 Authorization 头。显式写了 api_key_env 却没设，仍然报错（说明配置写错了）。
//   - Spec.Upstream 留空：背后不一定是 OpenAI 的模型，不拿 openai/ 的价格去算钱。
package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/w23x0/Vox/contract"
)

const (
	defaultEndpoint = "https://api.openai.com/v1"
	defaultKeyEnv   = "OPENAI_API_KEY"
	vendor          = "openai"
)

// 协议名（配置 api 的取值）。
const (
	apiChat        = "chat"
	apiRealtime    = "realtime"
	apiTranslation = "translation"
)

func init() { contract.Register("openai", Driver{}) }

// Driver 是 OpenAI driver。
type Driver struct{}

type config struct {
	Model     string `json:"model"`
	Endpoint  string `json:"endpoint"`
	APIKeyEnv string `json:"api_key_env"`
	APIKey    string `json:"api_key"`
	// API 强制指定协议（chat / realtime / translation）；空 = 按模型名判断。
	API string `json:"api"`
	// TranscriptionModel 是出原文字幕用的转写模型。实时翻译缺省 gpt-realtime-whisper（官方参考文档
	// session.update 样例里的值）；实时对话缺省不开（上游默认关，开了另外计费）。"none" = 不开。
	TranscriptionModel string `json:"transcription_model"`
}

// upstream 返回模型目录里的引用。只有官方地址才报 openai/<model>；自定义地址背后是什么模型、什么价格都不知道，留空
// （= 没声明上游，计费记为查不到价，兼容接口的 /v1/models 也不附目录信息），免得把第三方模型按 OpenAI 的价格算。
func (c config) upstream() string {
	if !isOfficial(c.Endpoint) {
		return ""
	}
	return "openai/" + c.Model
}

// isOfficial 判断 endpoint 是不是 OpenAI 官方地址（按主机名）。
func isOfficial(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}

// Open 解析配置并检查密钥是否存在（只检查有无，不读出来打印）。
func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("openai: bad config: %w", err)
		}
	}
	if c.Model == "" {
		return nil, fmt.Errorf("openai: config.model is required (e.g. gpt-realtime-translate, gpt-realtime-2, gpt-4.1-mini)")
	}
	if c.Endpoint == "" {
		c.Endpoint = os.Getenv("VOX_OPENAI_ENDPOINT")
	}
	if c.Endpoint == "" {
		c.Endpoint = defaultEndpoint
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" {
		return nil, fmt.Errorf("openai: endpoint %q must look like https://host/v1", c.Endpoint)
	}
	c.Endpoint = strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/")

	key := c.APIKey
	official := isOfficial(c.Endpoint)
	if key == "" && (official || c.APIKeyEnv != "") {
		// 缺省的 OPENAI_API_KEY 只用于官方地址：自定义地址背后可能是第三方中转，
		// 不能把 OpenAI 的密钥悄悄发过去。自定义地址要密钥就显式写 api_key_env 或 api_key。
		env := c.APIKeyEnv
		if env == "" {
			env = defaultKeyEnv
		}
		key = os.Getenv(env)
		// 官方地址必须有密钥；自定义地址显式指定的环境变量没设算配置错误。
		if key == "" {
			return nil, fmt.Errorf("openai: env %s is not set", env)
		}
		c.APIKeyEnv = env
	}
	c.APIKey = "" // 密钥只留在 model 的 key 字段一处，config 可能被打印或序列化

	api := c.API
	if api == "" {
		switch {
		case strings.Contains(c.Model, "translate"):
			api = apiTranslation
		case strings.Contains(c.Model, "realtime"):
			api = apiRealtime
		default:
			api = apiChat
		}
	}
	switch api {
	case apiTranslation:
		if c.TranscriptionModel == "" {
			c.TranscriptionModel = "gpt-realtime-whisper"
		}
		return &translationModel{cfg: c, key: key}, nil
	case apiRealtime:
		return &realtimeModel{cfg: c, key: key}, nil
	case apiChat:
		return &chatModel{cfg: c, key: key, http: &http.Client{}}, nil
	}
	return nil, fmt.Errorf("openai: unknown api %q (want chat, realtime or translation)", c.API)
}

// authHeader 是三种协议共用的鉴权头。和 openai-python 一样只用 Authorization: Bearer
// （testdata/sdk_*.json 的 handshake.headers）。没有密钥（只有自定义地址允许）时不发。
func authHeader(key string) http.Header {
	if key == "" {
		return http.Header{}
	}
	return http.Header{"Authorization": {"Bearer " + key}}
}

// transcription 返回要不要开转写、用哪个模型。
func transcription(cfgModel, paramModel string) string {
	m := cfgModel
	if paramModel != "" {
		m = paramModel
	}
	if m == "none" {
		return ""
	}
	return m
}
