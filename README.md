# Vox

用 Go 编写的**模型调用底座**和**网络底座**：统一对接各家模型，能做什么由接的模型决定；节点和节点之间、节点和模型服务商之间的信息流（文字、声音、图片……）也由它负责。同一份底座库既可以嵌进用户电脑上的客户端，也可以部署在服务器上（多租户）。

> **早期开发阶段**：底座库、兼容与流式网关和命令行工具已经有了，验证到什么程度见下方「当前状态」。

---

## 架构概览

- **底座库**：模型会话、帧、多租户、网关、节点之间的连接。不碰硬件，进程内调用和网络接口一致。别的程序经兼容接口（OpenAI / Anthropic 格式）调它。
- **[`app/`](app/README.md)** 是独立的 Go 模块，提供设备接入、热键、处理与交付、插件宿主及命令行工具 `voxpipe`。外部程序和服务由各自的插件接入。日常使用靠常驻程序 `voxd`，可以用命令操作，也可以打开[图形窗口](app/ui/README.md)（开发中）。

---

## 功能

- **兼容接口**：OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/realtime`、`/v1/realtime/translations`、转写会话 `/v1/realtime?intent=transcription`）与 Anthropic（`/v1/messages`、`/v1/models`）格式，现有 SDK 改 `base_url` 即可接入。
- **自家流式网关（协议 `0.1`）**：HTTP（Unary / SSE）、WebSocket（二进制音频帧 + JSON 控制帧，可旁听已有会话）、WebRTC（Opus ⇄ PCM16、纯 Go 流式重采样）。
- **多租户与节点** 支持在配置文件中划分租户、设置会话上限，用 Ed25519 机器身份、能力凭证和撤销名单管理接入。`vox speak` / `vox -node` 支持向获准的个人节点直传文字。
- **[多人协作与翻译服务](docs/dev/collaboration.md)** 可以只在听者本机翻译游戏语音。协作时按输入来源、可用通道和模型组合路线，核对授权后比较译文到达时间。同一份译文可以经不同通道送达，分别计时。自建服务端可分别启用协商、WebRTC 牵线、字幕中继和指定模型代译。
- **`voxpipe`**（`app/cmd/voxpipe`）：命令行流水线。按程序抓音或用麦克风 → 调模型 → 字幕打在终端、声音输出到耳机或虚拟麦克风。
- **桌面服务**（`app/desktop`）供 Go 程序嵌入，提供 dictate、实时翻译、配置、历史记录和[本机插件](docs/dev/plugins.md)。插件按来源和去向分别授权。暂停对外发送时，本机读取和接收仍可继续。

---

## 当前状态

「真测过」= 用真密钥调过真上游；其余只有编译、vet、单测、本机回环，或对照厂商官方 SDK 发出的字节和文档样例。

| 项目 | 状态 |
|---|---|
| 阿里云（`dashscope`） | **真测过**：OpenAI 兼容文本、`qwen3.8-livetranslate` 实时翻译、`qwen-audio-3.1-asr-flash` 整段识别（手动提交；分说话人只用单人音频试过）。其余识别模型、只出文字的翻译模式、短期令牌仅对照文档。账号只用免费额度（2026-12-11）：`qwen3.5-livetranslate` 额度已用完，`qwen3-asr-flash`（含 `-realtime`）报 `Arrearage` |
| OpenAI（`openai`）/ Gemini（`gemini`） | 实时对话、实时翻译、识别、短期令牌**都仅对照文档 / SDK，未真测** |
| `echo` | 内置调试驱动，不需要密钥 |
| 整段录音识别（`transcribe`） | **真测过** `qwen-audio-3.1-asr-flash`（2026-12-17，一段系统自带的短英文人声，入口 `TestLiveWAV`，默认跳过）。其他模型只用本地假服务验过 |
| 边说边出字（`transcribe.Stream`） | 只用本地假模型、本地假的百炼实时识别服务（WebSocket，事件形状照文档）和隔离沙盒验过；**没连过真的实时识别服务**（`qwen3-asr` 系账号欠费） |
| 兼容接口 | 用官方 SDK 打 echo 验过；真上游只走过阿里云那几条 |
| 自定义渠道地址 | 只用本地假服务和单测验过 |
| 节点之间（`talk`） | 已用测试模型和本机回环验证发送端自行调用或转发已有文字、接收端拒绝代调与原声。未验证跨设备 NAT 穿透 |
| [多人协作](docs/dev/collaboration.md) | 同一会话可按来源收发文字、字幕、语音和图片，多个获准听者可共享一次代译。本机验证了听者独立处理、双方协商、回环 WebRTC 直连、授权中继及代译。命令行分进程验证了字幕中继、服务方额度代译和用户临时授权代译。百炼与 Gemini 使用模拟服务，协作连接插件已用本地服务验证字幕中继和三端共享一次服务方代译，尚未验证公网或真实厂商授权 |
| `app/` 音频与 `voxpipe` | 依赖 PipeWire（带 `pipewire-pulse`）或 PulseAudio。音频在无头沙盒里测过 |
| `app/desktop`、`voxd` | 通过本地模拟设备和模型验证录音、识别、重试、暂停外发、独立撤权和共享翻译。`voxd` 在隔离目录里验证了启动、命令、装插件和退出，并真连过一次阿里云。未验证真实桌面上的热键、粘贴、物理麦克风或第三方应用 |

### 已知限制

- 兼容接口不支持图片输入、工具调用（`tools`）、`/v1/messages/count_tokens`；`/v1/realtime` 对不发 `turn_end` 的 driver 靠 1 秒静默兜底。
- 阿里云约 60 秒没识别到说话会被服务端断开，靠自动重连兜底。

---

## 快速开始

### 1. 运行底座库（无需密钥）

需要 **Go 1.27+**。若需要 WebRTC 音频，还需安装 `gcc` 与 `libopus` 开发包（Debian/Ubuntu：`sudo apt install pkg-config libopus-dev`）；否则使用 `CGO_ENABLED=0` 或 `-tags noopus` 构建即可。

```sh
go build -o bin/ ./cmd/...
set -a; . ./.env; set +a                      # 可选：配置 DASHSCOPE_API_KEY 后会启用 qwen / livetranslate profile
./bin/vox -addr 127.0.0.1:8080                # 首次启动会在 ~/.config/vox/token 生成本机令牌
```

另开一个终端，用内置的 `echo` profile 测试兼容接口与自有网关：

```sh
export VOX_TOKEN=$(cat ~/.config/vox/token)

# OpenAI 兼容接口
curl -s localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $VOX_TOKEN" \
  -d '{"model":"echo","messages":[{"role":"user","content":"你好"}]}'

# 自家网关接口
curl -s localhost:8080/v1/profiles -H "Authorization: Bearer $VOX_TOKEN"
curl -s localhost:8080/v1/unary  -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"echo","input":"hi"}'
curl -sN localhost:8080/v1/stream -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"echo","input":"你好"}'

# 冒烟探针与测试
./bin/voxprobe -addr 127.0.0.1:8080 ws        # WebSocket 回环 + 旁听
./bin/voxprobe -addr 127.0.0.1:8080 rtc       # WebRTC 回环
go test ./...
```

常用运行选项：

- **多租户**：`./bin/vox -config tenants.json`，通过 `X-Vox-Tenant` 请求头选择租户。配置示例：
  ```json
  {"tenants":[{"id":"a","max_sessions":100,"profiles":{"qwen":{"driver":"dashscope","config":{"model":"qwen-plus"}}}}]}
  ```
- **WebRTC ICE / TURN**：缺省为空（本机或局域网够用）；可通过 `-ice-server stun:host:port` 重复添加，TURN 凭据写在配置文件的 `webrtc.ice_servers` 字段中。
- **自定义百炼地域或反代**：设置 `VOX_ALIYUN_ENDPOINT`（如 `https://dashscope-intl.aliyuncs.com`，反代可带路径前缀），HTTP 与 WebSocket 路径由 driver 自动拼接。

### 2. voxpipe（命令行流水线）

需要 PipeWire（带 `pipewire-pulse`）或 PulseAudio。

```sh
cd app && go build -o bin/ ./cmd/voxpipe
set -a; . ../.env; set +a
./bin/voxpipe -list                   # 列出正在出声的程序与麦克风
./bin/voxpipe -listen firefox -to zh  # 程序声音 → 字幕 / 耳机
./bin/voxpipe -speak -to en           # 默认麦克风 → 虚拟麦克风
```

### 3. voxd（后台宿主和插件）

常驻在后台，托管系统能力（模型、麦克风、文字输出、通知、全局热键）和插件进程；语音输入 `dictate` 等具体应用由[插件](app/plugins)提供。需要 Linux，全局热键需要桌面支持 GlobalShortcuts portal（KDE、Hyprland 等）。

```sh
cd app && go build -o ~/.local/bin/voxd ./cmd/voxd
voxd                                  # 常驻，以下命令在另一个终端运行
voxd key                              # 粘贴阿里云百炼的密钥，不会显示
voxd status                           # voxd help 列出全部命令
voxd call workspace                   # 查看已安装插件；安装、能力授权和 dictate 设置也走 call，见 docs/dev/plugins.md
```

### 4. 插件验证

在仓库根目录运行以下命令，使用临时配置、本地回环和模拟模型验证字幕分发与多人协作。插件测试需要 Python 3。

```sh
cd app
go test -count=1 ./desktop -run 'TestEmbeddedPluginSnapshots|TestPluginsShareOneResult|TestDesktopSharedTranslation'
```

[本机插件接口](docs/dev/plugins.md)说明了如何通过 `desktop.Core` 连接独立进程、选择来源和撤销授权。系统依赖及旧版问题见 [app 模块说明](app/README.md)。

---

## 目录结构

```text
contract/           统一契约：Frame、Mode、Sink、Model/Driver 接口、编译期注册表（零外部依赖）
queue/              单个接收方的有界帧队列：Reliable（背压）/ Realtime（丢旧帧并计数）
hub/                一对多扇出分发：各订阅者独立队列与策略，支持按 Kind 过滤
engine/             租户与会话生命周期、选路、超时、会话上限、用量/延迟钩子
transcribe/         给客户端用：一段 WAV 录音 → 全文；边录边识别（Duplex，预览 + 定稿全文）
channel/            给客户端用：渠道（协议、地址、密钥）→ 模型的配置读写（密钥存 0600 文件）
drivers/            模型驱动：echo、dashscope、openai、gemini
stream/             机器身份（Ed25519）、能力凭证、撤销名单、Conn 抽象（WS / WebRTC）
node/               节点握手、操作权限、信令牵线
routing/            按输入、单向通道和模型组合路径，核对授权、比较端到端耗时
catalog/            模型目录与价格快照（models.dev + LiteLLM 快照 + 补充表）
gateway/            网关公共层（线上格式、协议版本、鉴权与租户解析）
  ├─ compatgw/      OpenAI / Anthropic 兼容接口
  ├─ httpgw/        HTTP 控制面、/v1/unary、/v1/stream（SSE）
  ├─ wsgw/          WebSocket 流式与旁听
  ├─ rtcgw/         WebRTC（Pion v4）信令、Opus ⇄ PCM16 与重采样
  ├─ nodegw/        节点入口、放行名单与信令牵线
  ├─ peergw/        个人节点之间的文字直传（talk）
  ├─ flowgw/        会话、授权通道匹配、按需求协商与分发信息
  ├─ captiongw/     定向字幕接口适配、字幕中继与受限模型代译
  └─ entry/         本机入口组装（令牌与 Origin 校验）
media/              音频处理：libopus 封装（cgo，可选）、纯 Go Kaiser 窗 sinc 重采样
cmd/                命令行入口：vox（底座库作为服务运行）、voxprobe（冒烟探针）

app/                和系统打交道的能力代码（独立 Go 模块）
  ├─ audio/         纯 Go Pulse 协议客户端（按程序抓音、播放、虚拟麦克风）
  ├─ shortcuts/     全局热键（xdg-desktop-portal）
  ├─ pipeline/      流水线与断线重连
  ├─ captionfeed/   字幕快照格式 v1（jsonl 录制与回放）
  ├─ desktop/       Go 桌面服务、dictate、实时翻译和插件宿主
  ├─ internal/fakeportal/  测试用的 GlobalShortcuts 服务
  ├─ cmd/voxpipe/   命令行流水线
  ├─ cmd/voxd/      常驻程序：dictate 和插件，用命令控制
  ├─ ui/            Electron 窗口：总览、设置和插件自带的页面，数据来自 voxd
  ├─ plugin/        插件清单和 JSON 行协议
  └─ plugins/       字幕便笺、VRChat 聊天框和协作连接
```

---

## 文档

- [开发者文档](docs/dev/README.md)：接口说明与快速上手
  - [兼容接口（OpenAI / Anthropic）](docs/dev/compat.md)
  - [鉴权与令牌](docs/dev/auth.md)
  - [本机插件](docs/dev/plugins.md)
  - [多人协作与翻译服务](docs/dev/collaboration.md)
  - [字幕快照格式（captionfeed v1）](docs/dev/captionfeed.md)
  - [自家网关协议](docs/dev/protocol.md)
  - [编写模型 driver](docs/dev/drivers.md)
