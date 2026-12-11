# Driver

driver 把一家厂商的模型接进统一契约（`contract`）。编译期注册，`cmd/vox` 里空白 import 决定编进哪些；不支持热加载。

## 现有 driver 的状态

「真测过」= 用真密钥调过真上游；「仅对照文档」= 没有密钥，协议对照厂商官方 SDK 发出的字节和官方文档样例（见 ROADMAP「没有密钥的厂商怎么验证」）。

| driver | 协议（按模型名分流） | 形态 | 状态 |
|---|---|---|---|
| `echo` | 回环，不连上游 | 全部 | 测试用，不需要密钥 |
| `dashscope` | 其他模型名：OpenAI 兼容 chat/completions | Unary / 流式 | **真测过**（qwen-flash + 官方 openai SDK）。错误映射只真测到 `Arrearage`（欠费）；`finish_reason` = length / content_filter 仅对照 SDK |
| | `*-livetranslate-*`：实时音视频翻译 WebSocket | Duplex | **真测过**（桌面 App M1）。`error` 事件处理、用量字段仅对照 SDK |
| | 名字带 `asr` 或 `paraformer*`：语音识别，五种接口（兼容 chat、原生同步、run-task WebSocket、Realtime WebSocket、录音文件异步） | Unary；流式两种也能 Duplex | **只真测过 `qwen-audio-3.1-asr-flash`**（原生同步接口，含语种提示、热词、分说话人，2026-12-11）；其余接口和模型仅对照文档 / SDK，见 `drivers/dashscope/asr.go` 文件头 |
| `openai` | 其他：Chat Completions；`*realtime*`：GA `/v1/realtime`；`*translate*`：`/v1/realtime/translations` | Unary / 流式；Duplex | **仅对照文档**（openai-python 3.65） |
| `gemini` | Live API（BidiGenerateContent）；`*translate*` 走翻译配置；`*transcribe*live*` 实时转写；其余 `*transcribe*` 走 Interactions API 整段转写 | Duplex；整段转写 Unary | **仅对照文档**（google-genai 3.7；转写按 2026-12-11 的 ai.google.dev 文档） |

每个 driver 包的文件头写了配置项、调用参数和「没把握」的地方，以那里为准。概要：

| driver | profile 配置 | 调用参数（`params`） |
|---|---|---|
| `echo` | 全可选：`audio`（声明一路 PCM 格式，用来测重采样）、`upstream`（声明上游模型，测计费）、`usage`（每次调用上报的固定用量）、`delay_ms`（假装慢路，测选路）、`ready`（Duplex 先发一个 CtlReady，假装实时模型握手，测延迟探测）、`asr`（扮识别模型：只收音频，「文字」是音频时长，测转写入口）、`tts`（扮合成语音：每个字 20 ms 提示音，测 `/v1/audio/speech`）、`image`（扮生图：纯色图，测 `/v1/images/generations`）；`asr` / `tts` / `image` 三选一 | `max_tokens`（Unary / 流式按字符截断）；`tts` 只收 `voice`、`language`、`format`（只能 `pcm16`）、`sample_rate`；`image` 只收 `size`、`n`（1–4）、`format`（`png` / `jpeg`）；其余一律 `ErrBadInput` |
| `dashscope` | `model`（缺省 `qwen-flash`）、`endpoint`、`api_key_env`（缺省 `DASHSCOPE_API_KEY`）、`asr_api`（识别模型名认不出接口时指定：openai / dashscope / ws / realtime / filetrans） | chat：原样合并进请求体；livetranslate：`target_language`、`source_language`、`voice`、`modality`（`text` = 只出文本，不生成译音）；识别：`source_language`（`language` 同义）、`vocabulary`、`diarize`、`enable_itn`（只给 qwen3-asr / filetrans） |
| `openai` | `model`（必填）、`endpoint`、`api_key_env`（缺省 `OPENAI_API_KEY`，只用于官方地址；自定义地址要密钥须显式写）、`api`（强制 chat / realtime / translation）、`transcription_model` | chat：原样合并；realtime：`voice`、`source_language`、`transcription_model`、`modality`、`instructions`；translation：`target_language`、`transcription_model`（不能只出文字，`modality: text` 报错） |
| `gemini` | `model`（必填）、`endpoint`、`api_version`、`api_key_env`（缺省 `GEMINI_API_KEY` / `GOOGLE_API_KEY`）、`translate` | `target_language`、`echo_target_language`、`source_language`、`voice`、`instructions`、`modality`（翻译模型只收 `audio`）；转写模型只收 `source_language`（BCP-47）、`vocabulary`、`diarize`（只有整段的 `gemini-transcribe-1`） |

短期令牌（`contract.TokenIssuer` / `TokenOpener`，给熟人之间「对方调」用，见 [auth.md](auth.md#熟人互相说话talk)）：`openai`（Realtime / 实时翻译的 client secret）、`gemini`（Live 的 ephemeral token）、`dashscope`（只给 livetranslate 签临时 API Key，实时接口收不收文档没写）支持，**都仅对照文档 / SDK，未真测**；`echo` 签假令牌供回环测试。凭令牌打开时只认令牌配置，不读任何本机密钥。

实时翻译能力（`Spec.LiveTranslate`，见 `contract/ability.go`）：统一参数 `target_language`、`source_language`、`modality`。`TextOnly` 表示能只出字幕（`modality: text`，不生成译音、不按语音输出计费），只出字幕时的目标语种表在 `TextTargets`。目前只有 `dashscope` 的 livetranslate 声明（只出文本时多 31 种目标语种，**仅对照文档，未真测**）；`openai` 翻译和 `gemini` 翻译模型文档里没有只出文字的用法，收到 `modality: text` 报 `ErrBadInput`。

语音识别能力（`Spec.Transcribe`，见 `contract/ability.go`）：统一参数 `source_language`、`vocabulary`（自定义词，最多 `Vocabulary` 个）、`diarize`（模型自己分说话人，结果每段另发一条带 `Caption.Speaker` 的定稿原文字幕）。声明的有：`dashscope` 的识别模型（`qwen-audio-3.1-asr-flash` 语种表 + 热词 2000 + 分说话人，真测过；`qwen-audio-3.x` 流式 / 3.0 照文档写语种表和热词；其余只声明「语种当提示、不给就自动」）、`gemini` 的 `gemini-transcribe-live-1`（Duplex，词表 1000）和 `gemini-transcribe-1`（Unary，词表 1000 + 分说话人，**都仅对照文档，未真测**）、`echo` 的 `asr` 模式。

密钥只按环境变量名引用，配置文件里不写明文（`api_key` 字段只给进程内嵌入用，桌面 App 从系统钥匙串取出后传进来）。

自定义地址：
- `openai`：`endpoint` 主机不是 `api.openai.com`（本机 Ollama / vLLM / 自建兼容服务）时可以不给密钥，这时不发 `Authorization` 头（显式写了 `api_key_env` 但没设仍报错）；`Spec.Upstream` 留空，不按 OpenAI 的价格计费。
- `dashscope` / `gemini`：厂商自己的地址只取协议和主机；别的主机（挂在路径前缀下的反代，如 `https://proxy.example.com/gemini`）保留路径前缀，协议路径接在后面。

## 模型说明（`KnownModel.Description` → `Spec.Description`）

各家模型差异很大，按能力分类说不清，所以**每个模型能做什么逐个写一段中文说明**：输入输出、调用方式（Unary / 流式 / Duplex）、语种、值得一提的功能和限制、有没有真测过。给 App 用户（设置页「模型」里每个模型下面那行字）和插件作者（`/v1/models` 的 `description`）看，程序挑模型、校验参数仍看结构化字段。

- **只写一处**：写在 driver 的已知模型表（`Channel().Models` 的 `KnownModel.Description`，各 driver 的 `knownModels`）里；`Spec()` 用 `contract.DescribeKnown(knownModels, 模型名)` 取同一句填进 `Spec.Description`。表里没有的模型（自定义地址上手填的名字）留空。
- **内置模型表**挑同产品级别最新的模型（ROADMAP「模型表」），每个都要有说明；`gateway/compatgw` 的 `TestKnownModelDescriptions` 检查每个已知模型都有说明、打开后 `Spec.Description` 一致。
- `Spec.Input` / `Spec.Output` 声明收、出哪几类帧（`text` / `audio` / `image`），新写的 `Spec()` 都要填：合成语音、生图模型没有能力结构体，网关和插件靠它认。

## 合成语音与生成图片的约定

这两类模型不加能力结构体（`contract.LiveTranslate` / `Transcribe` 那样的），靠 `Spec` 的 `Modes`、`Input` / `Output`、`AudioOut` 认出来，能做什么写在说明里。调用形状（`contract/ability.go` 末尾有同样的约定）：

**合成语音（TTS）**

| | |
|---|---|
| `Spec` | `Modes` 含 `Unary` 和 / 或 `ServerStream`；`Input = [text]`，`Output = [audio]`；`AudioOut` 声明缺省输出（尽量 pcm16 单声道，兼容接口只能转换这个）；`AudioIn = nil` |
| 输入 | 纯文本帧，多帧按顺序拼成一段（消息帧取文字）；没文字、或收到音频 / 图片帧报 `ErrBadInput` |
| 输出 | 若干 `KindAudio` 帧（按顺序拼起来是整段语音）+ `turn_end`。`Codec` 是实际编码：pcm16 时采样率按 `AudioOut`（或参数 `sample_rate`）；压缩格式（mp3……）时 `Data` 是编码文件的连续片段 |
| 统一参数 | `voice`（各家音色 ID 原样传）、`language`、`format`（Vox 的 codec 名；空 = `AudioOut`）、`sample_rate`、`instructions`（语气提示）、`speed`（语速倍数）；不支持的报 `ErrBadInput`。其余厂商参数照厂商的名字透传，在包注释里写清 |
| 用量 | 按字符计的报 `InputChars`，按 token 的报 token，按时长的报 `OutputAudioSeconds` |

**生成图片**

| | |
|---|---|
| `Spec` | `Modes = [Unary]`；`Input = [text]`（能收参考图的加 `image`），`Output = [image]` |
| 输入 | 纯文本帧（或消息帧的文字）拼成提示词；`KindImage` 帧（`png` / `jpeg` / `webp`，一帧一张完整文件）是要编辑的原图或参考图，不支持的报 `ErrBadInput`；提示词为空报 `ErrBadInput` |
| 输出 | 每张图一个 `KindImage` 帧（`Codec` 是 `png` / `jpeg` / `webp`，`Data` 是完整文件）+ `turn_end`。厂商改写了提示词时，可以在对应图片帧之前发一个纯文本帧（兼容接口填进 `revised_prompt`） |
| 统一参数 | `size`（`"宽x高"`，driver 换成各家写法）、`n`、`format`（`png` / `jpeg` / `webp`）；不支持的报 `ErrBadInput`。其余（`quality`、`style`、`seed`、`negative_prompt`……）照厂商的名字透传，在包注释里写清 |
| 用量 | 按张计的报 `Images`，按 token 的报 token（图片 token 填 `InputImageTokens` 等细分） |

兼容接口 `/v1/audio/speech`、`/v1/images/generations` 按这两条调模型（[compat.md](compat.md#音频与图片)），echo 的 `tts` / `image` 模式是参照实现。

## 写一个新 driver

### 1. 接口

```go
type Driver interface{ Open(config json.RawMessage) (Model, error) } // 解析 profile 配置，启动时调用一次
type Model interface{ Run(ctx context.Context, call Call) error }      // 一次交互；可被多个会话并发调用
type Describer interface{ Spec() Spec }                                // 可选：声明形态、音频格式、上游模型、说明、收发帧大类
type Channeler interface {                                             // 可选：能当桌面 App 的「渠道」用
	Channel() ChannelInfo                                         // 名字、官方地址、可选接口类型、已知模型（带说明）
	ChannelConfig(ChannelModel) (json.RawMessage, error)          // 把地址 + 密钥 + 模型名拼成自己的配置
}
```

`Call` 里：`Mode`（Unary / ServerStream / Duplex）、`Params`（调用参数，只有你自己解释）、`In`（输入帧，调用方关闭）、`Out`（输出，`Put` 可能阻塞，不能并发调用）、`Report`（上报用量增量）、`Thread`（续接句柄，不支持就返回 `ErrThreadNotFound`）。

### 2. 规矩

- **形态**：不支持的 `Mode` 返回 `contract.ErrUnsupported`。
- **输入**：`message` 帧（`contract.Message`）是完整对话历史，一条一帧；纯 `text` 帧视为一条 user 消息（连续多个拼成一条）。Duplex 下纯 `text` 帧 = 用户说了一句。音频是 `pcm16`，采样率是你在 `Spec.AudioIn` 里声明的（网关负责重采样）。不认识的内容片段返回 `ErrBadInput`，别悄悄丢掉。
- **输出**：文本模型发纯 `text` 增量帧；语音识别 / 翻译发 `caption` 快照帧（`contract.Caption`，同 ID 覆盖、最后一条 `final`）；音频发 `pcm16`，采样率见 `Spec.AudioOut`；图片一帧一张完整文件（见上面的约定）。`Seq` 内核编，`TS` 可留 0。
- **结束原因**：每轮最后一帧之后发 `contract.TurnEnd{Reason: …}.Frame()`。被长度上限截断报 `length`，别报 `stop`——兼容接口靠它填 `finish_reason`。不知道边界可以不发。
- **错误**：调用方的错用 `fmt.Errorf("%w: …", contract.ErrBadInput)`（→ 400）；上游拒绝时返回 `*contract.UpstreamError`，按厂商文档把错误码归进 `Class`（决定 HTTP 状态码），`Code` 填厂商原始码。网络断这类没有厂商码的直接返回普通 error（→ 502）。
- **取消**：`ctx` 取消时尽快返回并关掉上游连接。
- **用量**：只报上游真实返回的数，拿不到留 0，不要估算；出错或取消前也要先把已确定的用量报上来。
- **密钥**：`Open` 时只检查有无，不打印。

### 3. 注册

```go
package upper

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/w23x0/Vox/contract"
)

func init() { contract.Register("upper", Driver{}) }

type Driver struct{}

func (Driver) Open(json.RawMessage) (contract.Model, error) { return model{}, nil }

type model struct{}

func (model) Spec() contract.Spec {
	return contract.Spec{Modes: []contract.Mode{contract.Unary, contract.ServerStream}}
}

// Run 把输入的文本转成大写回出去。
func (model) Run(ctx context.Context, c contract.Call) error {
	if c.Mode == contract.Duplex {
		return contract.ErrUnsupported
	}
	for f := range c.In {
		text := string(f.Data)
		if f.Codec == contract.CodecMessage {
			var m contract.Message
			if err := json.Unmarshal(f.Data, &m); err != nil {
				return err
			}
			text = ""
			for _, p := range m.Content {
				text += p.Text
			}
		}
		if err := c.Out.Put(ctx, contract.Text(strings.ToUpper(text))); err != nil {
			return err
		}
	}
	return c.Out.Put(ctx, contract.EndTurn(contract.TurnStop))
}
```

放在 `drivers/upper/`，在 `cmd/vox/main.go` 里加 `_ "github.com/w23x0/Vox/drivers/upper"`，配置里写 `{"driver":"upper"}` 就能用，兼容接口和自家协议都通。

### 4. 测试

- **HTTP 类上游**：`httptest.Server` 回放厂商文档里的响应样例。
- **WebSocket 类上游**：`drivers/internal/wsfake` 起假上游；`drivers/testdata/sdk_capture.py` 把官方 SDK 指向同一个假服务器，录下它真正发出的握手和消息（`testdata/sdk_*.json`），测试逐项比对我们发的和 SDK 发的。
- 上游只给追加文本、不给句子边界时，用 `drivers/internal/caption` 切句成快照。
- 在包注释里写清「真测过 / 仅对照文档」、对照的 SDK 版本、没把握的地方，并更新上面的状态表。
