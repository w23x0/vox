# Vox

用 Go 编写的**模型调用底座**和**网络底座**：统一对接各家模型，能做什么由接的模型决定；节点和节点之间、节点和模型服务商之间的信息流（文字、声音、图片……）也由它负责。同一颗内核既可以作为库嵌进用户电脑上的客户端，也可以部署在服务器上（多租户）。

> **早期开发阶段**：内核、兼容与流式网关、插件接口和 Linux 桌面原型已经有了，验证到什么程度见下方「当前状态」。

---

## 架构概览

- **内核（Core）**：模型会话、帧、多租户、网关、节点之间的连接。不碰硬件，进程内调用和网络接口一致。
- **客户端外壳**：对接操作系统——音频采集、虚拟麦克风、悬浮字幕、托盘、全局热键、密钥存放。目前只有 Linux 桌面原型（`app/`，Wails v3 + React 19 + shadcn/ui）。
- **插件**：对接第三方软件，和外壳之间经本机接口交换信息流。既支持外壳托管启停的独立插件，也支持寄生在别的软件里的插件。

---

## 功能

### Linux 桌面外壳（原型）

- **流水线**：一个输入（程序声音 / 麦克风）+ 一个模型 + 若干输出（悬浮字幕 / 耳机 / 虚拟麦克风）。现在存好了两条：`listen`（按程序抓音 → 字幕、耳机）和 `speak`（麦克风 → 虚拟麦克风、字幕；在任何能选麦克风的软件里选「Vox 虚拟麦克风」即可，对方不用装 Vox）。每个输出可单独开关；只开字幕时，能只出文字的模型不额外生成语音。
- **渠道 → 模型**：同一协议可配多个渠道、自定义反代或本地地址、手填模型名；密钥目前存在系统钥匙串（Secret Service）。
- **悬浮字幕与本机字幕页**：悬浮窗基于 `gtk-layer-shell`（置顶、点穿、不抢焦点）；本机 `/captions` 字幕页给 OBS 浏览器源等使用。两者共用 `app/frontend/src/caption` 的显示引擎，样式数据在 `app/captionstyle`。
- **后台常驻**：关主窗口只隐藏到托盘，悬浮字幕、全局热键、本机接口照常运行；设置存在 `~/.config/vox/app-settings.json`。

### 插件

随 App 附带两个独立插件，默认不启用（「设置 → 插件」里打开）：

- **`vrchat`**：把 `speak` 流水线的译文发到 VRChat 聊天框。
- **`pairing`**：两台 Vox 节点互贴配对码后直接互通，一方说话、另一方看字。会话开始时按实测延迟决定由哪一端调模型；用说话方签的短期令牌付费，或经对方允许用对方的额度。

外壳也能从本地目录或 `.zip` / `.tar.gz` 地址安装其他独立插件，并在设置页里内嵌插件自带的设置界面。见 [docs/dev/plugins.md](docs/dev/plugins.md)。

### 内核与网关

- **兼容接口**：OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/realtime`、`/v1/realtime/translations`、转写会话 `/v1/realtime?intent=transcription`、`/v1/audio/transcriptions`、`/v1/audio/speech`、`/v1/images/generations`）与 Anthropic（`/v1/messages`、`/v1/models`）格式，现有 SDK 改 `base_url` 即可接入；字幕快照格式 `captionfeed v1`。
- **自家流式网关（`0.1 experimental`）**：HTTP（Unary / SSE）、WebSocket（二进制音频帧 + JSON 控制帧，可旁听已有会话）、WebRTC（Opus ⇄ PCM16、纯 Go 流式重采样）。
- **多租户与节点**：配置文件划分租户与会话上限（`X-Vox-Tenant`）；Ed25519 机器身份、能力凭证、撤销名单、节点协议（`talk` / 信令牵线）。

---

## 当前状态

「真测过」= 用真密钥调过真上游；其余只有编译、vet、单测、本机回环，或对照厂商官方 SDK 发出的字节和文档样例。

| 项目 | 状态 |
|---|---|
| 阿里云（`dashscope`） | **真测过**：OpenAI 兼容文本、`qwen3.8-livetranslate` 实时翻译、`qwen-audio-3.1-asr-flash` 整段识别（手动提交；分说话人只用单人音频试过）。其余识别模型、只出文字的翻译模式、短期令牌仅对照文档。账号只用免费额度（2026-12-11）：`qwen3.5-livetranslate` 额度已用完，`qwen3-asr-flash`（含 `-realtime`）报 `Arrearage` |
| OpenAI（`openai`）/ Gemini（`gemini`） | 实时对话、实时翻译、识别、短期令牌**都仅对照文档 / SDK，未真测** |
| `echo` | 内置调试驱动，不需要密钥 |
| 兼容接口 | 用官方 SDK 打 echo 验过；真上游只走过阿里云那几条。三家 driver 都还没有合成语音、生图模型，`/v1/audio/speech`、`/v1/images/generations` 只对 echo 有用 |
| 自定义渠道地址 | 只用本地假服务和单测验过 |
| Linux 桌面外壳 | 原型。依赖 PipeWire（带 `pipewire-pulse`）或 PulseAudio；悬浮字幕只支持带 `wlr-layer-shell` 的 Wayland（KDE Plasma / Sway / Hyprland / labwc 等，不支持 GNOME / X11）。只有编译、vet、单测和本机回环，近期界面、插件页、本机字幕页没在真桌面上看过；VRChat 插件没对真 VRChat 发过 |
| `pairing` 插件 | 只用 echo 和本机回环（两套内核、真插件进程）验过：没跨真机、没调真模型、没测 NAT 和牵线打洞；延迟数据只在内存里 |
| Windows / macOS / 移动端 | 没开工 |

### 已知限制

- 兼容接口不支持图片输入、工具调用（`tools`）、`/v1/messages/count_tokens`；`/v1/realtime` 对不发 `turn_end` 的 driver 靠 1 秒静默兜底。
- 没有独立显卡时悬浮窗要关掉 WebKit 硬件加速（自动检测 `/dev/dri/renderD*`，可用 `VOX_OVERLAY_GPU=never` 强制）。
- 阿里云约 60 秒没识别到说话会被服务端断开，靠自动重连兜底。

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
./bin/voxpipe -listen firefox -to zh  # 程序声音 → 字幕 / 耳机
./bin/voxpipe -speak -to en           # 默认麦克风 → 虚拟麦克风
```

桌面 App 也支持调试参数，例如：

```sh
./run.sh -listen <程序ID> -out <输出设备>   # 启动后自动开始 listen 流水线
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
  ├─ peergw/        节点之间 talk 的两端（本机调 / 对方调 / Relay）
  └─ entry/         本机入口组装（令牌与 Origin 校验），cmd/vox 与桌面 App 共用
media/              音频处理：libopus 封装（cgo，可选）、纯 Go Kaiser 窗 sinc 重采样
cmd/                命令行入口：vox（内核服务）、voxprobe（冒烟探针）

app/                Linux 桌面外壳（独立 Go 模块，进程内嵌入 Core；Wails v3 + React）
  ├─ audio/         纯 Go Pulse 协议客户端（按程序抓音、播放、虚拟麦克风）
  ├─ channel/       渠道 → 模型配置与密钥管理
  ├─ pipeline/      流水线与断线重连
  ├─ pairing/       配对的内核部分（配对码、名单、节点入口与 talk）
  ├─ captionbus/    外壳唯一字幕总线
  ├─ captionfeed/   字幕快照格式 v1（jsonl 录制与回放）
  ├─ captionstyle/  通用字幕样式数据（JSON）
  ├─ pluginapi/     本机插件接口（0.1 试验）与 /captions 本机字幕页
  ├─ pluginhost/    独立插件安装、启停、设置托管与状态监控
  ├─ cmd/voxpipe/   无界面流水线排查工具
  └─ frontend/      React + TypeScript + Tailwind v4 + shadcn/ui（src/caption/ 为共享字幕引擎）

plugins/            随 App 附带的独立插件（plugins/build.sh 编译至 App 旁的 plugins/）
  ├─ vrchat/        VRChat 聊天框转发插件
  └─ pairing/       配对插件（含自带设置页）
```

---

## 文档

- [开发者文档](docs/dev/README.md)：接口说明与快速上手
  - [兼容接口（OpenAI / Anthropic）](docs/dev/compat.md)
  - [鉴权与令牌](docs/dev/auth.md)
  - [插件](docs/dev/plugins.md)
  - [字幕快照格式（captionfeed v1）](docs/dev/captionfeed.md)
  - [自家网关协议](docs/dev/protocol.md)
  - [编写模型 driver](docs/dev/drivers.md)
