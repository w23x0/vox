# Vox

> **v2 重写中**：用 Go 从零搭建一个「模型调用内核」——统一对接各家 AI 模型（文本、语音、实时双工、生图……），
> 同一颗内核既能跑在个人电脑上，也能部署成中继服务器。

## v1 去哪了？

v1（Rust + Tauri 的实时语音翻译桌面应用）已归档，完整历史都在：

- 分支 [`legacy/v1-rust`](https://github.com/w23x0/Vox/tree/legacy/v1-rust)
- 标签 [`v1-rust-final`](https://github.com/w23x0/Vox/releases/tag/v1-rust-final)
- 旧版发布包仍在 [Releases](https://github.com/w23x0/Vox/releases)（v0.1.0 – v0.3.2）

## v2 目录结构

```
contract/           统一契约：Frame、Mode、Sink、Model/Driver 接口、编译期 driver 注册表（零外部依赖）
queue/              单个接收方的有界帧队列：Reliable（满则阻塞背压）/ Realtime（满则丢最旧并计数）
hub/                一对多分发：一个来源 → N 个订阅者，各自队列与策略，按 Kind 过滤
engine/             租户与会话生命周期：context 级联取消、超时、会话上限、用量/延迟钩子
drivers/echo/       回环 driver，冒烟验证整条链路用
drivers/dashscope/  阿里云百炼：OpenAI 兼容文本（Unary + SSE）、实时音视频翻译（livetranslate）、语音识别（ASR，未真测）
drivers/openai/     OpenAI：Chat、Realtime、Realtime Translation（仅对照文档 / SDK，未真测）
drivers/gemini/     Gemini Live：实时对话与翻译（仅对照文档 / SDK，未真测）
stream/             机器身份（Ed25519）、能力式凭证、撤销名单、Conn 抽象（streamws / streamrtc）
node/               节点协议（握手、talk）与信令牵线
catalog/            模型目录：上下文、模态、价格（models.dev + LiteLLM 快照 + 补充表）
gateway/            网关共用的线上格式（JSON 帧、二进制帧头）、协议版本号、鉴权与租户解析
gateway/httpgw/     HTTP：控制面 + /v1/unary + /v1/stream（SSE）
gateway/compatgw/   兼容接口：OpenAI Chat / Responses / Realtime / Realtime Translation、Anthropic Messages、/v1/models
gateway/wsgw/       WebSocket：二进制音频帧 + JSON 控制帧，支持旁听已有会话
gateway/rtcgw/      WebRTC（Pion v4）：HTTP offer/answer 信令，边界上 Opus ⇄ PCM16 转码 + 重采样，NACK/RTCP 报告/TWCC，DataChannel 走控制
gateway/nodegw/     节点入口与牵线：熟人凭本机签的凭证连进来（放行名单、撤销），连接交给 peergw 的 talk
gateway/entry/      一整套本机入口的组装（套上令牌和 Origin 检查），cmd/vox 和桌面 App 共用
media/opus/         libopus 薄封装（cgo；CGO_ENABLED=0 或 -tags noopus 时是报「不可用」的桩）
media/resample/     纯 Go 流式重采样（Kaiser 窗 sinc 多相 FIR，阻带约 90 dB）
cmd/vox/            可执行入口
cmd/voxprobe/       手工冒烟客户端（WebSocket / WebRTC 回环）

app/                桌面 App（独立 Go 模块，内核以库的形式进程内嵌入；Wails v3 + React）
app/audio/          平台音频：程序/麦克风列表、按程序采集、播放、虚拟麦克风（Linux：Pulse 原生协议，纯 Go）
app/pipeline/       翻译流水线：采集 → 内核会话 → 播放 + 字幕 / 对熟人说话，断线自动重连
app/pairing/        熟人配对的 Core：配对码、熟人名单、节点入口（配对插件在跑时才开）、talk 的两端
app/captionfeed/    字幕快照格式 v1（jsonl 录制），各显示出口共用的输入
app/captionstyle/   通用字幕样式数据（扁平 JSON），悬浮字幕和以后的其他承载方共用
app/cmd/voxpipe/    不开界面跑一条流水线，排查音频与端到端验证用
app/frontend/       界面（React + TypeScript + Vite，组件用 shadcn/ui + Tailwind v4）
app/frontend/src/caption/  共享字幕显示模块：样式数据 → CSS、条目增删、渲染（悬浮字幕窗和以后的 OBS 浏览器源共用）
```

## 如何运行

**接入 Vox（OpenAI / Anthropic 兼容接口、字幕格式、网关协议、写 driver）看 [开发者文档](docs/dev/README.md)**，
里面有不需要任何密钥的快速开始。哪些接口承诺稳定、哪些是试验，也写在那里。

需要 Go 1.27+。WebRTC 音频还需要 gcc 和 libopus 开发包（Debian/Ubuntu：`sudo apt install libopus-dev`）；
没有的话用 `CGO_ENABLED=0` 或 `-tags noopus` 构建，其余功能不受影响，WebRTC 只剩 DataChannel（带音频的 offer 回 501）。

```sh
go build -o bin/ ./cmd/...
set -a; . ./.env; set +a          # 可选：有 DASHSCOPE_API_KEY 时才会出现 qwen profile
./bin/vox -addr 127.0.0.1:8080
export VOX_TOKEN=$(cat ~/.config/vox/token)   # 本机令牌，首次启动时生成

curl -s localhost:8080/v1/profiles -H "Authorization: Bearer $VOX_TOKEN"
curl -s localhost:8080/v1/unary  -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"echo","input":"hi"}'
curl -s localhost:8080/v1/unary  -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"qwen","input":"你好"}'
curl -sN localhost:8080/v1/stream -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"qwen","input":"数到五"}'

./bin/voxprobe -addr 127.0.0.1:8080 ws    # WebSocket 回环 + 旁听
./bin/voxprobe -addr 127.0.0.1:8080 rtc   # WebRTC 回环

go test ./...
```

多租户：`./bin/vox -config tenants.json`，格式为
`{"tenants":[{"id":"a","max_sessions":100,"profiles":{"qwen":{"driver":"dashscope","config":{"model":"qwen-plus"}}}}]}`，
请求用 `X-Vox-Tenant` 头选择租户。

WebRTC 的 ICE 服务器缺省为空（本机/局域网够用）；`-ice-server stun:host:port` 可重复添加，
TURN 凭据写在配置文件的 `"webrtc":{"ice_servers":[{"urls":["turn:host:3478"],"username":"…","credential":"…"}]}` 里。

`VOX_ALIYUN_ENDPOINT` 可覆盖百炼地域根地址（如 `https://dashscope-intl.aliyuncs.com`；反代可带路径前缀），
HTTP 与 WebSocket 路径由 driver 自己拼。

## 如何运行桌面 App（Linux）

依赖：Go 1.27+、Node/npm、gcc、`libgtk-3-dev`、`libwebkit2gtk-4.1-dev` 与 `libgtk-layer-shell-dev`、PipeWire（带 pipewire-pulse）或 PulseAudio，
以及 Wails CLI：

```sh
go install -tags gtk3 github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
```

构建与启动（在 `app/` 下）：

```sh
cd app
wails3 build                  # 生成 TS 绑定 → 构建前端 → 编译，产物 bin/vox-app
./run.sh                      # 启动；缺图形会话变量时自动补上，并读取 ../.env
```

Wails 3.1 在 Linux 默认用 GTK4 + WebKitGTK 6.0；`Taskfile.yml` 里固定加了 `gtk3` 标签，对应上面装的 GTK3 依赖。
`app/` 是单独的 Go 模块（`replace` 指向仓库根），在仓库根 `go build ./...` 只编内核，不需要 GTK。
在 `app/` 里跑 `go vet -tags gtk3 ./...` 之前需要先 `wails3 build` 一次（`frontend/dist` 要存在才能 embed）。

API Key：界面里填写后存进系统钥匙串（Secret Service，KDE 上是 KWallet，GNOME 上是 GNOME Keyring）。
开发时也可以不填，`run.sh` 会从仓库根 `.env` 读。

两条流水线：

- **听懂别人**：选一个正在出声的程序（比如浏览器、游戏），只抓它自己的声音，译音播到系统默认输出设备，字幕显示在窗口与悬浮字幕里。
- **让别人听懂我**：麦克风 → 译音输出到「Vox 虚拟麦克风」。第一次开始时会建好这个设备，App 退出时删除；在 Discord 等软件里把输入设备选成它即可。

每条流水线的字幕和译音（耳机 / 虚拟麦克风）各自可开关；只开字幕时不要求模型出语音。

设置存在 `~/.config/vox/app-settings.json`（旧版存在窗口里的设置第一次启动时自动迁移）。关掉主窗口只是隐藏：
悬浮字幕、全局热键、本机接口继续工作，从系统托盘图标的菜单里「打开主窗口」或「退出」（再启动一次 App 也会叫回主窗口）。

**悬浮字幕**：把字幕叠在所有窗口（包括全屏视频、游戏）上面，鼠标点穿、不抢焦点。
只支持带 wlr-layer-shell 协议的 Wayland 桌面（KDE Plasma、Sway、Hyprland、labwc 等），基于 gtk-layer-shell；
GNOME 和 X11 会话不支持，界面里开关会置灰并写明原因。
外观与显示预设由通用样式数据（`app/captionstyle`，JSON）决定，在「设置 → 悬浮字幕」里可调，实时生效。

**插件**：外壳对接系统，插件对接软件。随 App 附带两个插件，默认都不启用，在「设置 → 插件」里打开：
VRChat（把「让别人听懂我」的字发进 VRChat 聊天框）和熟人配对（两台 Vox 互贴配对码后，一方说话、另一方看字）。
别的插件可以从本地文件夹或地址安装；怎么写插件见 [docs/dev/plugins.md](docs/dev/plugins.md)。

不开界面排查（同一套流水线代码）：

```sh
cd app && go build -o bin/ ./cmd/voxpipe
set -a; . ../.env; set +a
./bin/voxpipe -list                          # 正在出声的程序与麦克风
./bin/voxpipe -listen firefox -to zh         # 听进来
./bin/voxpipe -speak -to en                  # 说出去（默认麦克风 → 虚拟麦克风）
```

桌面 App 也有几个排查用参数：`./run.sh -listen <程序> -out <设备>` 启动后自动开始「听进来」，
`-overlay` 本次强制打开悬浮字幕，`-caption-style style.json` 本次使用一份样式 JSON（只写要改的字段）。
