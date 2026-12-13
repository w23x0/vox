# Vox

用 Go 编写的**模型调用底座**和**网络底座**：统一对接各家模型，能做什么由接的模型决定；节点和节点之间、节点和模型服务商之间的信息流（文字、声音、图片……）也由它负责。同一份底座库既可以嵌进用户电脑上的客户端，也可以部署在服务器上（多租户）。

> **早期开发阶段**：底座库、兼容与流式网关和命令行工具已经有了，验证到什么程度见下方「当前状态」。

---

## 架构概览

- **底座库**：模型会话、帧、多租户、网关、节点之间的连接。不碰硬件，进程内调用和网络接口一致。别的程序经兼容接口（OpenAI / Anthropic 格式）调它。
- **`app/`**：和操作系统打交道的能力代码（按程序抓音、虚拟麦克风、全局热键）、命令行工具 `voxpipe`，以及桌面客户端：共用的 Go 桌面核心（`app/desktop`）+ 同一份 TypeScript 界面 + 两套薄外壳（Wails v3、Electron，还没二选一）。以前的 Linux 桌面 App（界面、悬浮字幕、插件）已经删掉，代码在标签 `app-prototype-final` 里，只作参考。

---

## 功能

- **兼容接口**：OpenAI（`/v1/chat/completions`、`/v1/responses`、`/v1/realtime`、`/v1/realtime/translations`、转写会话 `/v1/realtime?intent=transcription`）与 Anthropic（`/v1/messages`、`/v1/models`）格式，现有 SDK 改 `base_url` 即可接入。
- **自家流式网关（协议 `0.1`）**：HTTP（Unary / SSE）、WebSocket（二进制音频帧 + JSON 控制帧，可旁听已有会话）、WebRTC（Opus ⇄ PCM16、纯 Go 流式重采样）。
- **多租户与节点**：配置文件划分租户与会话上限（`X-Vox-Tenant`）；Ed25519 机器身份、能力凭证、撤销名单、节点协议（`talk` / 信令牵线），两个节点之间按延迟选调用方（`vox speak` / `vox -node`）。
- **`voxpipe`**（`app/cmd/voxpipe`）：命令行流水线。按程序抓音或用麦克风 → 调模型 → 字幕打在终端、声音输出到耳机或虚拟麦克风。
- **桌面客户端**（`app/shell`，Linux）：常驻托盘，关窗后继续常驻、再次启动唤起已有窗口；开机自启可开关（XDG 登录自启）；两套外壳共用一把单实例锁，同一时刻只常驻一个 Vox。界面只显示真实状态（托盘、自启、渠道配置概况），离线可用，不连任何服务器、不用登录、不需要另外启动 `vox`。

---

## 当前状态

「真测过」= 用真密钥调过真上游；其余只有编译、vet、单测、本机回环，或对照厂商官方 SDK 发出的字节和文档样例。

| 项目 | 状态 |
|---|---|
| 阿里云（`dashscope`） | **真测过**：OpenAI 兼容文本、`qwen3.8-livetranslate` 实时翻译、`qwen-audio-3.1-asr-flash` 整段识别（手动提交；分说话人只用单人音频试过）。其余识别模型、只出文字的翻译模式、短期令牌仅对照文档。账号只用免费额度（2026-12-11）：`qwen3.5-livetranslate` 额度已用完，`qwen3-asr-flash`（含 `-realtime`）报 `Arrearage` |
| OpenAI（`openai`）/ Gemini（`gemini`） | 实时对话、实时翻译、识别、短期令牌**都仅对照文档 / SDK，未真测** |
| `echo` | 内置调试驱动，不需要密钥 |
| 整段录音识别（`transcribe`） | 只用本地假的百炼服务和单测验过；经它真调 `qwen-audio-3.1-asr-flash` **还没做**（入口 `TestLiveWAV`，默认跳过） |
| 兼容接口 | 用官方 SDK 打 echo 验过；真上游只走过阿里云那几条 |
| 自定义渠道地址 | 只用本地假服务和单测验过 |
| 节点之间（`talk`） | 只用 echo 和本机回环验过：没跨真机、没调真模型、没测 NAT 和牵线打洞；延迟数据只在内存里 |
| `app/` 音频与 `voxpipe` | 依赖 PipeWire（带 `pipewire-pulse`）或 PulseAudio。音频在无头沙盒里测过 |
| 桌面客户端（`app/shell`） | 两套外壳都只在**隔离沙盒**里真跑过（bwrap + 私有会话总线 + 无头 sway + 假托盘面板，`make test-sandbox`）：托盘登记、后台启动、托盘打开 / 退出、界面开关自启、关窗常驻、同外壳和跨外壳的单实例唤起、无托盘时关窗即退出、面板晚于 Vox 出现时补登记托盘、SIGTERM / SIGKILL 后无残留进程、普通运行不往配置目录写东西。**没在真实桌面环境（GNOME / KDE 面板、X11）里跑过**，没验证真实登录时的自启；Electron 在沙盒外可能要求 Chromium 沙盒（`chrome-sandbox` 的 setuid 或用户命名空间）可用；还没有打包（`.deb` / AppImage）；单实例只做了 Linux / unix |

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

### 3. 桌面客户端（Linux）

需要 Node 22+ / npm；Wails 外壳另需 `gcc`、`pkg-config`、GTK3 与 WebKitGTK 4.1 开发包（Debian/Ubuntu：`libgtk-3-dev libwebkit2gtk-4.1-dev`）。两套外壳功能相同，任选一个运行：

```sh
cd app/shell
make all            # npm ci、构建界面，再编出 bin/vox-wails 和 bin/voxdesktop（Electron 的 Go 子进程）
./bin/vox-wails     # Wails 外壳（单个可执行文件）
npx electron .      # Electron 外壳
make check          # TypeScript 类型检查 + go vet
make test-sandbox   # 在 bwrap 私有沙盒里真的启动两套外壳测一遍（需要 bwrap、dbus-run-session、sway、wtype）
```

- 加 `--background` 启动（开机自启项就是这么启动的）：有托盘时只进托盘，没有托盘时照常开窗口。
- 没有托盘（例如没装扩展的 GNOME）时关窗即退出，免得界面被藏起来找不回；有托盘时关窗只销毁窗口、留在托盘。
- 开机自启写在 `~/.config/autostart/vox.desktop`，指向打开它的那个外壳；只有在界面里切换时才写，普通运行不改任何配置。

---

## 目录结构

```text
contract/           统一契约：Frame、Mode、Sink、Model/Driver 接口、编译期注册表（零外部依赖）
queue/              单个接收方的有界帧队列：Reliable（背压）/ Realtime（丢旧帧并计数）
hub/                一对多扇出分发：各订阅者独立队列与策略，支持按 Kind 过滤
engine/             租户与会话生命周期、选路、超时、会话上限、用量/延迟钩子
transcribe/         给客户端用：一段 WAV 录音 → 全文（语音输入）
channel/            给客户端用：渠道（协议、地址、密钥）→ 模型的配置读写（密钥存 0600 文件）
drivers/            模型驱动：echo、dashscope、openai、gemini
stream/             机器身份（Ed25519）、能力凭证、撤销名单、Conn 抽象（WS / WebRTC）
node/               节点协议（握手、talk）与信令牵线
catalog/            模型目录与价格快照（models.dev + LiteLLM 快照 + 补充表）
gateway/            网关公共层（线上格式、协议版本、鉴权与租户解析）
  ├─ compatgw/      OpenAI / Anthropic 兼容接口
  ├─ httpgw/        HTTP 控制面、/v1/unary、/v1/stream（SSE）
  ├─ wsgw/          WebSocket 流式与旁听
  ├─ rtcgw/         WebRTC（Pion v4）信令、Opus ⇄ PCM16 与重采样
  ├─ nodegw/        节点入口、放行名单与信令牵线
  ├─ peergw/        节点之间 talk 的两端（起点调 / 终点调 / Relay）
  └─ entry/         本机入口组装（令牌与 Origin 校验）
media/              音频处理：libopus 封装（cgo，可选）、纯 Go Kaiser 窗 sinc 重采样
cmd/                命令行入口：vox（底座库作为服务运行）、voxprobe（冒烟探针）

app/                和系统打交道的能力代码（独立 Go 模块）
  ├─ audio/         纯 Go Pulse 协议客户端（按程序抓音、播放、虚拟麦克风）
  ├─ shortcuts/     全局热键（xdg-desktop-portal）
  ├─ pipeline/      流水线与断线重连
  ├─ captionfeed/   字幕快照格式 v1（jsonl 录制与回放）
  ├─ desktop/       桌面应用核心（纯 Go）：单实例、开机自启、托盘可用性、界面状态，两套外壳共用
  ├─ cmd/voxpipe/   命令行流水线
  ├─ cmd/voxdesktop/  Electron 外壳的 Go 子进程（经标准输入输出提供 desktop 核心）
  └─ shell/         桌面外壳（独立 Go 模块，隔离 cgo / GTK 依赖）：frontend/ 共用 TS 界面、wails/、electron/、test/ 沙盒测试
```

---

## 文档

- [开发者文档](docs/dev/README.md)：接口说明与快速上手
  - [兼容接口（OpenAI / Anthropic）](docs/dev/compat.md)
  - [鉴权与令牌](docs/dev/auth.md)
  - [字幕快照格式（captionfeed v1）](docs/dev/captionfeed.md)
  - [自家网关协议](docs/dev/protocol.md)
  - [编写模型 driver](docs/dev/drivers.md)
