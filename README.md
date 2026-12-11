# Vox

用 Go 编写的**模型调用底座**和**网络底座**，加各系统的本机客户端：统一对接各家模型，能做什么由接的模型决定，并负责用户节点、中继和模型服务商之间的连接。同一颗内核既可以作为库进程内嵌入桌面客户端，也可以直接部署为多租户中继服务。

> **当前处于早期开发阶段**：核心引擎、兼容与流式网关、插件体系及 Linux 桌面原型已落地，细节与验证现状见下方说明。

---

## 架构概览

Vox 按「**内核 → 客户端外壳 → 插件**」三层划分：

- **Core（内核）**：负责模型会话、帧流转、多租户、协议网关与节点互通。不接触具体硬件，跨平台，进程内调用与网络接口保持一致。
- **客户端外壳（Shell）**：负责具体操作系统的音频采集、虚拟麦克风、悬浮字幕、系统托盘、全局热键与钥匙串。**外壳对接系统**；目前有 Linux 桌面原型（`app/`，Wails v3 + React 19 + shadcn/ui）。
- **插件（Plugins）**：**插件对接第三方软件与扩展能力**，和外壳之间通过本机接口交换信息流。同时支持由外壳托管启停的独立插件，以及寄生在第三方软件里的插件（如 OBS 浏览器源、社区客户端插件）。

---

## 核心能力

### 实时语音翻译桌面端（Linux 原型）

- **两条独立流水线**
  - **听懂别人**：按程序抓音（浏览器、游戏、聊天软件等），译音播到耳机 / 默认输出设备，字幕同步显示在主窗口与悬浮字幕中。
  - **让别人听懂我**：采集麦克风声音，将译音输出到「Vox 虚拟麦克风」（在 Discord 等任意软件中选作输入设备即可，对方无需安装 Vox），并支持输出到字幕或熟人配对。
  - 每条流水线的**字幕**与**译音**均可独立开关；只开字幕时，支持仅出文本的模型不会额外请求语音输出。
- **渠道 → 模型两层配置**：支持同协议配置多个渠道、自定义反代或本地服务地址、手填模型名；API Key 存入系统钥匙串（Secret Service：KWallet / GNOME Keyring）。
- **悬浮字幕与本地字幕页**：桌面悬浮窗基于 `gtk-layer-shell`（置顶、鼠标点穿、不抢焦点），样式在「设置 → 悬浮字幕」中实时调整；本机同时提供 `/captions` 字幕页供 OBS 浏览器源等外部承载方使用，两者共用同一套前端字幕引擎。
- **后台常驻**：关闭主窗口仅隐藏到系统托盘，悬浮字幕、全局热键与本机接口继续运行；设置保存在 `~/.config/vox/app-settings.json`。

### 插件体系

随桌面 App 附带两个独立插件（默认不启用，可在「设置 → 插件」中开启）：

- **`vrchat`**：将「让别人听懂我」的译文发送到 VRChat 聊天框。
- **`pairing`（熟人配对）**：两台 Vox 互贴配对码后互通，一方说话、另一方看字。会话开始时按实测延迟选择由哪一端调用模型；支持说话人签发短期令牌（谁说话谁出钱）或经对方允许使用对方额度代调。

外壳也支持从本地目录或 `.zip` / `.tar.gz` 地址安装其他独立插件，并支持在设置页内嵌插件自带的设置界面。插件开发文档见 [docs/dev/plugins.md](docs/dev/plugins.md)。

### 模型调用内核与兼容网关

- **稳定兼容接口**：支持 OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/realtime`、`/v1/realtime/translations`、转写会话 `/v1/realtime?intent=transcription`）与 Anthropic（`/v1/messages`、`/v1/models`）格式，以及字幕快照格式 `captionfeed v1`。新加的 OpenAI 格式 `/v1/audio/transcriptions`（整段转写，WAV）、`/v1/audio/speech`（合成语音）、`/v1/images/generations`（生图）只用 echo 验过，是否纳入稳定承诺待定。`/v1/models` 带每个模型的中文说明。现有 SDK 修改 `base_url` 即可接入。
- **自有流式网关（`0.1 experimental`）**：提供 HTTP（Unary / SSE）、WebSocket（二进制音频帧 + JSON 控制帧，支持旁听已有会话）与 WebRTC（边界上完成 Opus ⇄ PCM16 转码与纯 Go 流式重采样）。
- **多租户与节点网络**：支持通过配置文件划分多租户与会话上限（`X-Vox-Tenant`），内置 Ed25519 机器身份、能力凭证、撤销名单与节点协议（`talk` / 信令牵线），便于自建中继节点以减少跨地域绕路延迟。

---

## 当前状态与支持范围

项目坚持诚实区分「真测过」与「仅编译 / 单测 / 对照文档验证」：

| 类别 | 项目 | 当前状态 |
|---|---|---|
| **模型驱动** | 阿里云百炼（`dashscope`） | OpenAI 兼容文本与 `livetranslate` 实时翻译**已真测**；仅出文本模式与语音识别（ASR）仅对照文档，未真测 |
| **模型驱动** | OpenAI（`openai`） | Chat / Realtime / Realtime Translation **仅对照官方文档与 SDK**，未真测 |
| **模型驱动** | Gemini Live（`gemini`） | 实时对话与翻译**仅对照官方文档与 SDK**，未真测 |
| **模型驱动** | 回环驱动（`echo`） | 内置调试驱动，无需任何密钥即可验证完整链路 |
| **运行平台** | 内核（`cmd/vox`） | 纯 Go 跨平台；WebRTC 音频依赖 `libopus`（可用 `CGO_ENABLED=0` 或 `-tags noopus` 构建，此时仅保留 DataChannel） |
| **运行平台** | Linux 桌面外壳（`app/`） | **原型阶段**。依赖 PipeWire（带 `pipewire-pulse`）或 PulseAudio；悬浮字幕仅支持带 `wlr-layer-shell` 的 Wayland 桌面（KDE Plasma / Sway / Hyprland / labwc 等，不支持 GNOME / X11）。编译、vet、单测与本机回环已通过；近期界面改动、插件页、本机字幕页、VRChat 与跨机熟人配对尚未在真桌面与真实网络下逐一实测 |
| **运行平台** | Windows / macOS / 移动端 | 尚未开工 |

更多边界、已知限制与待讨论项见 [docs/ROADMAP.md](docs/ROADMAP.md)。

---

## 快速开始

### 1. 运行内核（无需密钥）

需要 **Go 1.27+**。若需要 WebRTC 音频，还需安装 `gcc` 与 `libopus` 开发包（Debian/Ubuntu：`sudo apt install pkg-config libopus-dev`）；否则使用 `CGO_ENABLED=0` 或 `-tags noopus` 构建即可。

```sh
go build -o bin/ ./cmd/...
set -a; . ./.env; set +a                      # 可选：配置 DASHSCOPE_API_KEY 后会启用 qwen / livetranslate profile
./bin/vox -addr 127.0.0.1:8080                # 首次启动会在 ~/.config/vox/token 生成本机令牌
```

另开一个终端，用内置的 `echo` profile 测试兼容接口与自有网关：

```sh
export VOX_TOKEN=$(cat ~/.config/vox/token)

# OpenAI 兼容接口（稳定）
curl -s localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $VOX_TOKEN" \
  -d '{"model":"echo","messages":[{"role":"user","content":"你好"}]}'

# 自有网关接口（0.1 试验）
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

### 2. 构建并运行 Linux 桌面 App

系统依赖：Go 1.27+、Node.js / npm、gcc、`pkg-config`、`libgtk-3-dev`、`libwebkit2gtk-4.1-dev`、`libgtk-layer-shell-dev`、`libopus-dev`、PipeWire（带 `pipewire-pulse`）或 PulseAudio，以及 Wails v3 CLI：

```sh
go install -tags gtk3 github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
```

在 `app/` 目录下构建与启动：

```sh
cd app
wails3 build     # 生成 TS 绑定 → 构建前端 → 编译附带插件到 bin/plugins/ → 产出 bin/vox-app
./run.sh         # 启动；缺少图形会话变量时自动补全，并加载仓库根 .env（如有）
```

> 说明：Wails 3.1 在 Linux 默认使用 GTK4 + WebKitGTK 6.0，本项目在 `app/Taskfile.yml` 中固定使用 `-tags gtk3` 以匹配 GTK3 + WebKit2GTK 4.1 依赖。`app/` 为独立 Go 模块，在仓库根目录执行 `go build ./...` 仅构建内核，不需要 GTK 依赖。

无界面排查流水线（与桌面 App 共用同一套音频与流水线代码）：

```sh
cd app && go build -o bin/ ./cmd/voxpipe
set -a; . ../.env; set +a
./bin/voxpipe -list                   # 列出正在出声的程序与麦克风
./bin/voxpipe -listen firefox -to zh  # 听进来
./bin/voxpipe -speak -to en           # 说出去（默认麦克风 → 虚拟麦克风）
```

桌面 App 也支持调试参数，例如：

```sh
./run.sh -listen <程序ID> -out <输出设备>   # 启动后自动开始「听进来」
./run.sh -overlay -caption-style style.json # 本次强制开启悬浮字幕并加载临时样式 JSON
./run.sh -replay captions.jsonl             # 回放录制的字幕快照，无需音频设备与模型
```

---

## 目录结构

```text
contract/           统一契约：Frame、Mode、Sink、Model/Driver 接口、编译期注册表（零外部依赖）
queue/              单个接收方的有界帧队列：Reliable（背压）/ Realtime（丢旧帧并计数）
hub/                一对多扇出分发：各订阅者独立队列与策略，支持按 Kind 过滤
engine/             租户与会话生命周期、选路、超时、会话上限、用量/延迟钩子
drivers/            模型驱动：echo、dashscope、openai、gemini
stream/             机器身份（Ed25519）、能力凭证、撤销名单、Conn 抽象（WS / WebRTC）
node/               节点协议（握手、talk）与信令牵线
catalog/            模型目录与价格快照（models.dev + LiteLLM 快照 + 补充表）
gateway/            网关公共层（线上格式、协议版本、鉴权与租户解析）
  ├─ compatgw/      OpenAI / Anthropic 兼容接口（稳定）
  ├─ httpgw/        HTTP 控制面、/v1/unary、/v1/stream（SSE）
  ├─ wsgw/          WebSocket 流式与旁听
  ├─ rtcgw/         WebRTC（Pion v4）信令、Opus ⇄ PCM16 与重采样
  ├─ nodegw/        节点入口、放行名单与信令牵线
  ├─ peergw/        熟人 talk 两端（本机调 / 对方调 / Relay）
  └─ entry/         本机入口组装（令牌与 Origin 校验），cmd/vox 与桌面 App 共用
media/              音频处理：libopus 封装（cgo，可选）、纯 Go Kaiser 窗 sinc 重采样
cmd/                命令行入口：vox（内核服务）、voxprobe（冒烟探针）

app/                Linux 桌面外壳（独立 Go 模块，进程内嵌入 Core；Wails v3 + React）
  ├─ audio/         纯 Go Pulse 协议客户端（按程序抓音、播放、虚拟麦克风）
  ├─ channel/       渠道 → 模型配置与钥匙串密钥管理
  ├─ pipeline/      翻译流水线与断线重连
  ├─ pairing/       熟人配对 Core（配对码、名单、节点入口与 talk）
  ├─ captionbus/    外壳唯一字幕总线
  ├─ captionfeed/   字幕快照格式 v1（jsonl 录制与回放）
  ├─ captionstyle/  通用字幕样式数据（JSON）
  ├─ pluginapi/     本机插件接口（0.1 试验）与 /captions 本机字幕页
  ├─ pluginhost/    独立插件安装、启停、设置托管与状态监控
  ├─ cmd/voxpipe/   无界面流水线排查工具
  └─ frontend/      React + TypeScript + Tailwind v4 + shadcn/ui（src/caption/ 为共享字幕引擎）

plugins/            随 App 附带的独立插件（plugins/build.sh 编译至 App 旁的 plugins/）
  ├─ vrchat/        VRChat 聊天框转发插件
  └─ pairing/       熟人配对插件（含自带设置页）
```

---

## 文档导航

- [路线图与已定边界](docs/ROADMAP.md) — 项目定位、架构约束、真实现状与待讨论清单
- [使用场景与延迟分析](docs/SCENARIOS.md) — 本机与跨机用法、网络绕路与延迟分布
- [开发者文档](docs/dev/README.md) — 接口稳定性承诺与快速上手
  - [兼容接口（OpenAI / Anthropic）](docs/dev/compat.md)
  - [鉴权与令牌机制](docs/dev/auth.md)
  - [插件开发指南](docs/dev/plugins.md)
  - [字幕快照格式（captionfeed v1）](docs/dev/captionfeed.md)
  - [自有网关协议](docs/dev/protocol.md)
  - [编写模型 Driver](docs/dev/drivers.md)
