// Package dashscope 对接阿里云百炼（DashScope）。不依赖任何厂商 SDK，只用 net/http 和 WebSocket。
//
// 同一个 driver 按模型名分流：
//
//	*-livetranslate-*        实时音视频翻译，WebSocket Realtime API，Duplex（见 livetranslate.go）
//	名字带 asr / paraformer  语音识别，五种接口按模型名分（见 asr.go，仅对照文档 / SDK，未真测）
//	其他                     OpenAI 兼容 chat/completions，Unary / SSE 流式（见 chat.go）
//
// profile 配置（全部可选）：
//
//	{"model": "qwen-flash", "endpoint": "https://dashscope-intl.aliyuncs.com", "api_key_env": "DASHSCOPE_API_KEY"}
//
// 识别模型另有 asr_api（openai / dashscope / ws / realtime / filetrans）：强制走某种接口，模型名推断不出来时必填。
//
// endpoint 是地域根地址（只含协议和主机），HTTP 与 WebSocket 路径由 driver 拼接；
// 写 "auto" 时按密钥自动识别北京站 / 国际站（见 region.go）；
// 缺省读环境变量 VOX_ALIYUN_ENDPOINT，再缺省为北京地域。
package dashscope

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
	defaultEndpoint = "https://dashscope.aliyuncs.com"
	defaultModel    = "qwen-flash"
	defaultKeyEnv   = "DASHSCOPE_API_KEY"
)

func init() { contract.Register("dashscope", Driver{}) }

// Driver 是百炼 driver。
type Driver struct{}

type config struct {
	// reg 是地域（见 region.go），Open 里填。Endpoint 为 auto 时 Endpoint 先填北京站，
	// 支持换地域的模型（实时翻译、对话）改从 reg 取地址。
	reg *region

	Model     string `json:"model"`
	Endpoint  string `json:"endpoint"`
	APIKeyEnv string `json:"api_key_env"`
	// APIKey 直接给出密钥，只供进程内嵌入使用（桌面 App 从系统钥匙串取出后传进来）。
	// 配置文件里请用 api_key_env 引用环境变量，别写明文。
	APIKey string `json:"api_key"`
	// ASRAPI 强制识别模型走哪种接口，见 asr.go。给了它就按识别模型处理。
	ASRAPI string `json:"asr_api,omitempty"`
}

// upstream 返回模型目录里的引用（见 upstreamOf）。endpoint 为 auto 时按已试出的地域，还没试出来按北京站。
func (c config) upstream() string {
	if c.reg != nil {
		return upstreamOf(c.reg.current(), c.Model)
	}
	return upstreamOf(c.Endpoint, c.Model)
}

// Open 解析配置并在启动时就检查密钥是否存在（只检查有无，不读出来打印）。
// 密钥默认按环境变量名引用而不是写进配置，这样多租户各用各的 key 时配置文件里也没有明文。
func (Driver) Open(raw json.RawMessage) (contract.Model, error) {
	var c config
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, fmt.Errorf("dashscope: bad config: %w", err)
		}
	}
	if c.Model == "" {
		c.Model = defaultModel
	}
	if c.Endpoint == "" {
		c.Endpoint = os.Getenv("VOX_ALIYUN_ENDPOINT")
	}
	if c.Endpoint == "" {
		c.Endpoint = defaultEndpoint
	}
	if c.Endpoint == endpointAuto {
		c.Endpoint, c.reg = defaultEndpoint, autoRegion()
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("dashscope: endpoint %q must look like https://host or be %q", c.Endpoint, endpointAuto)
	}
	c.Endpoint = u.Scheme + "://" + u.Host // 只保留根地址，路径由各协议自己拼
	if c.reg == nil {
		c.reg = fixedRegion(c.Endpoint)
	}

	key := c.APIKey
	if key == "" {
		if c.APIKeyEnv == "" {
			c.APIKeyEnv = defaultKeyEnv
		}
		key = os.Getenv(c.APIKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("dashscope: env %s is not set", c.APIKeyEnv)
		}
	}
	c.APIKey = "" // 密钥只留在 model.key 一处，config 可能被打印或序列化

	if strings.Contains(c.Model, "-livetranslate-") {
		if c.ASRAPI != "" {
			return nil, fmt.Errorf("dashscope: asr_api does not apply to %s", c.Model)
		}
		return newLiveModel(c, key)
	}
	if c.ASRAPI != "" || isASRModel(c.Model) {
		return newASRModel(c, key)
	}
	return &chatModel{
		cfg: c, key: key,
		// 每个 Model 一个 client：复用连接池；不设 Timeout，生命周期完全交给 ctx。
		http: &http.Client{},
	}, nil
}
