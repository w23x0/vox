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
- **多租户与节点** 支持在配置文件中划分租户、设置会话上限，用 Ed25519 机器身份、能力凭证和撤销名单管理接入。`vox speak` / `vox -node` 支持双端通话。
- **[多人协作与翻译服务](docs/dev/collaboration.md)** 可以只在听者本机翻译游戏语音。协作时按输入来源、可用通道和模型组合路线，核对授权后比较译文到达时间。同一份译文可以经不同通道送达，分别计时。自建服务端可分别启用协商、WebRTC 牵线、字幕中继和指定模型代译。
- **`voxpipe`**（`app/cmd/voxpipe`）：命令行流水线。按程序抓音或用麦克风 → 调模型 → 字幕打在终端、声音输出到耳机或虚拟麦克风。
- **桌面客户端**（`app/shell`，Linux）：常驻托盘，关窗后继续常驻、再次启动唤起已有窗口；开机自启可开关（XDG 登录自启）；两套外壳共用一把单实例锁，同一时刻只常驻一个 Vox。不用登录、不需要另外启动 `vox`。
  - **语音输入**：全局热键可选「按住说话、松开识别」或「按一下开始、再按一下结束」（桌面不发松开、按住时连发按下都有处理），也可以从托盘菜单开始 / 结束 / 取消；模型声明了实时识别（如 `qwen3-asr-flash-realtime`）时边说边出字：界面和托盘提示里显示预览，预览从不粘贴，松开后只送出定稿全文一次，实时会话中断时用留着的整段录音改走整段识别；识别后文字粘贴到当前窗口（或只复制到剪贴板、只记历史）；可以选麦克风（选的设备不在了如实报错，不悄悄改录默认设备）。窗口关着也能用，托盘图标显示录音 / 识别中，失败时发桌面通知。整段识别前缺省自动调音量（整段一个增益，停顿里的底噪不抬，软限幅防削波）并裁掉首尾静音（前后各留 0.2 秒），关掉后送出原始录音；边说边出字送的始终是原始录音。录音最长时长可调（缺省 5 分钟，到点自动结束并识别）；可选「说完后静音 N 秒自动结束」（缺省关，开口说过话之后才计静音）。历史可搜索、复制、删除、清空，可设条数上限（超过删最旧的；读不懂的行不算、不删）。
  - **保留录音与重新识别**（缺省关）：打开后只在本机私有目录（`<数据目录>/vox/kept-audio`，0700 / 0600）留最近一段录音，失败后可以换模型、语种或密钥「重新识别上一段」（界面按钮或托盘菜单；保留的是原始录音，重新识别时按当时的设置整理一次，不叠加增益）；重新识别的结果只复制、不自动粘贴，同一时刻只排一段。关掉开关或点「清除」立刻删除，之前开始的录音不会再写回来；录音中途取消的段不保留。
  - 在「常驻」页点**检查**可以查看本机的模型配置、麦克风、全局热键、剪贴板、粘贴工具和托盘状态。这一步不会录音或调用服务商。点「测试识别通路」才会向刚检查过的模型发送 1 秒合成音，可能计费。更换渠道、密钥、模型或识别语言后需重新检查。测试不记历史、不粘贴，服务商回显的密钥会被替换成 `***`。
  - **设置**：在界面里增删改渠道（协议、自定义地址、手填模型）、填写 / 更换 / 清除密钥、选识别模型和语种、去标点 / 句末换行、启停全局热键；改完立即生效，重启后保留。

---

## 当前状态

「真测过」= 用真密钥调过真上游；其余只有编译、vet、单测、本机回环，或对照厂商官方 SDK 发出的字节和文档样例。

| 项目 | 状态 |
|---|---|
| 阿里云（`dashscope`） | **真测过**：OpenAI 兼容文本、`qwen3.8-livetranslate` 实时翻译、`qwen-audio-3.1-asr-flash` 整段识别（手动提交；分说话人只用单人音频试过）。其余识别模型、只出文字的翻译模式、短期令牌仅对照文档。账号只用免费额度（2026-12-11）：`qwen3.5-livetranslate` 额度已用完，`qwen3-asr-flash`（含 `-realtime`）报 `Arrearage` |
| OpenAI（`openai`）/ Gemini（`gemini`） | 实时对话、实时翻译、识别、短期令牌**都仅对照文档 / SDK，未真测** |
| `echo` | 内置调试驱动，不需要密钥 |
| 整段录音识别（`transcribe`） | 只用本地假的百炼服务和单测验过；经它真调 `qwen-audio-3.1-asr-flash` **还没做**（入口 `TestLiveWAV`，默认跳过） |
| 边说边出字（`transcribe.Stream`） | 只用本地假模型、本地假的百炼实时识别服务（WebSocket，事件形状照文档）和隔离沙盒验过；**没连过真的实时识别服务**（`qwen3-asr` 系账号欠费） |
| 兼容接口 | 用官方 SDK 打 echo 验过；真上游只走过阿里云那几条 |
| 自定义渠道地址 | 只用本地假服务和单测验过 |
| 节点之间（`talk`） | 已用测试模型和本机回环验证双端选路。未验证跨设备 NAT 穿透，延迟数据只在内存里 |
| [多人协作](docs/dev/collaboration.md) | 同一会话可按来源收发文字、字幕、语音和图片，多个获准听者可共享一次代译。本机验证了听者独立处理、双方协商、回环 WebRTC 直连、授权中继及代译。命令行分进程验证了字幕中继、服务方额度代译和用户临时授权代译。百炼与 Gemini 使用模拟服务，协作连接插件已用本地服务验证字幕中继和三端共享一次服务方代译，尚未验证公网或真实厂商授权 |
| `app/` 音频与 `voxpipe` | 依赖 PipeWire（带 `pipewire-pulse`）或 PulseAudio。音频在无头沙盒里测过 |
| 语音输入（桌面客户端） | 两套外壳均在隔离沙盒中用私有 PipeWire、合成音、假 portal 和本地假识别服务验证。覆盖全局热键两种用法、关窗录音、切换麦克风、静音自动结束后立刻录下一段、误触、服务拒绝、托盘操作、窗口与托盘重试、清除保留录音、实时预览、独立 Zenity 输入框只收到一次定稿、剪贴板与历史、自检、重启后自动绑定。历史上限、时长上限、实时中断回退、取消时关闭连接、`ydotool` 和 X11 路径只做了单测。没有在真实桌面、麦克风或识别模型上验证，自动调音量对识别准确率的影响未知。 |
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

两套外壳共用一份界面，构建需要 Node 22+ 和 npm。Wails 和可选悬浮层还需要 C 编译器、`pkg-config`、GTK3、WebKitGTK 4.1。悬浮层另用 `xxd`，Wayland 下还要有 `gtk-layer-shell` 和支持该协议的合成器。Debian / Ubuntu 上对应的开发包为 `libgtk-3-dev libwebkit2gtk-4.1-dev libgtk-layer-shell-dev`。缺少悬浮层依赖时仍可单独运行 `make electron` 构建客户端。

```sh
cd app/shell
make all            # npm ci、构建界面，再编出 bin/vox-wails 和 bin/voxdesktop（Electron 的 Go 子进程）
./bin/vox-wails     # Wails 外壳
npx electron .      # Electron 外壳
make check          # TypeScript 类型检查 + go vet
make test-sandbox   # 在 bwrap 私有沙盒里真的启动两套外壳测一遍（需要 bwrap、dbus-run-session、sway、wtype、wl-clipboard、zenity、PipeWire 和 pactl / paplay）
```

- 加 `--background` 启动（开机自启项就是这么启动的）：有托盘时只进托盘，没有托盘时照常开窗口。
- 没有托盘（例如没装扩展的 GNOME）时关窗即退出，免得界面被藏起来找不回；有托盘时关窗只销毁窗口、留在托盘。
- 开机自启写在 `~/.config/autostart/vox.desktop`，指向打开它的那个外壳；只有在界面里切换时才写，普通运行不改任何配置。

### 桌面翻译和插件

「翻译」页可选正在发声的程序、独立开启的协作麦克风或插件提供的声音。选定模型和目标语种后可以播放译音，翻译结果也能供插件使用。调用模型会使用自己的额度。关闭显示页面会保留处理，结束计费调用请点「停止翻译」。

「插件」页可以安装本地文件夹，也能安装 `make all` 放在 `bin/plugins/` 的可选包。首次启动没有默认插件、显示位置或服务器。安装后需要单独启用。带可执行程序的插件使用当前用户权限，请只启用可信软件。

- **字幕便笺**支持键入发言和独立阅读。**协作连接**接入指定服务。**OSC 聊天框**将定稿送至支持的公开聊天框。便笺和 OSC 需要 Python 3。
- **悬浮字幕**只带 HTML、CSS 和 JavaScript。启用后勾选要阅读的来源，可以同时看多路字幕和文字，选择在插件页阅读、独立打开或悬浮显示。悬浮层可调整大小、位置、字号和底色，从托盘可以全部隐藏。
- 试用时可以只启用便笺和悬浮字幕，在便笺里键入发言，在悬浮字幕里选择便笺来源。全程不需要联网或配置模型。
- 每个外发去向单独选择来源和接收范围。暂停对外发送时，本机显示与接收继续，恢复后只发送新内容。接入方法见[桌面插件](docs/dev/plugins.md)。

两套外壳在隔离的 Wayland 桌面上运行过，覆盖独立页面、悬浮层、焦点、鼠标穿透和退出清理。程序抓音、译音和模型调用使用了模拟设备与模型。尚未验证真实桌面、X11、第三方聊天应用或真实模型。

### 语音输入

1. 「模型」页：给渠道填密钥（或新建渠道：选协议、填地址、手填模型名），保存即生效。
2. 「语音输入」页：选识别模型（列出的是能识别的模型，标「实时」的能边说边出字，用不了的会写原因）、麦克风，选文字送到哪里。
3. 勾上「全局热键」：桌面会弹对话框让你选按键（Vox 不预设、不绕过桌面去读键盘）。用法可选按住说话、松开识别（桌面不发「松开」时再按一次结束），或按一下开始、再按一下结束。不支持全局热键的桌面可以用托盘菜单的「开始录音」，或界面上的「开始录音」按钮（这样录的不自动粘贴，免得粘进 Vox 自己）。

- 全局热键要桌面的 xdg-desktop-portal 带 GlobalShortcuts（据各家文档：KDE Plasma、GNOME 48 起有；wlroots 系的 xdg-desktop-portal-wlr 没有；桌面客户端还没在这些桌面上真用过）。启用时若系统里没有 `io.github.w23x0.vox.desktop`，会往 `~/.local/share/applications` 写一个最小的（portal 只认有 .desktop 的程序）。
- 录音通过 PipeWire（`pipewire-pulse`）或 PulseAudio 使用系统默认设备或选定的麦克风。按不到 0.3 秒当误触。误触和全程静音都不会连接识别服务。
- 单段默认最长 5 分钟，可在「语音输入」页选 1 至 20 分钟，服务商可能另有时长限制。按静音自动结束默认关闭，开启后从检测到说话才开始计静音。环境噪声大或声音很轻时可以手动结束。
- 整段识别默认自动调节音量并裁掉开头和结尾多余的静音，前后各留 0.2 秒。关闭这个选项就发送原始录音。保留录音默认关闭，开启后保存原始录音，重试时按当前设置处理。
- 开启「边说边出字」后，录音满 0.3 秒且收到声音才开始实时发送，开头的语音会一起补发，开头的静音最多带一秒。预览只显示。实时连接中断、丢帧或缺少定稿时，Vox 会自动重发一次整段录音，已经发送的部分可能重复计费。服务商明确拒绝时不重试。关闭「边说边出字」可改为录完才发送。
- 剪贴板和粘贴借系统里的命令：Wayland 用 `wl-copy`（wl-clipboard）+ `ydotool`（要 `ydotoold` 在跑）或 `wtype`（GNOME 不支持）；X11 用 `xclip` / `xsel` + `xdotool`。找不到粘贴工具时只复制到剪贴板，界面上有提示。粘贴后不还原旧剪贴板。
- 配置在 `~/.config/vox/`：`app-channels.json`（渠道）、`app-keys.json`（密钥）、`app-dictation.json`（语音输入设置），权限都是 600；文件坏了 Vox 不会覆盖，会在界面上报出来。历史在 `~/.local/share/vox/dictation-history.jsonl`（权限 600），打开「保留录音」时最近一段录音在 `~/.local/share/vox/kept-audio/last-recording.wav`（目录 700、文件 600）。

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
  ├─ peergw/        节点之间 talk 的两端（起点调 / 终点调 / Relay）
  ├─ flowgw/        多人会话、按需求协商、按来源和受众分发信息
  ├─ captiongw/     双人翻译协商、执行、字幕中继与受限模型代译
  └─ entry/         本机入口组装（令牌与 Origin 校验）
media/              音频处理：libopus 封装（cgo，可选）、纯 Go Kaiser 窗 sinc 重采样
cmd/                命令行入口：vox（底座库作为服务运行）、voxprobe（冒烟探针）

app/                和系统打交道的能力代码（独立 Go 模块）
  ├─ audio/         纯 Go Pulse 协议客户端（按程序抓音、播放、虚拟麦克风）
  ├─ shortcuts/     全局热键（xdg-desktop-portal）
  ├─ pipeline/      流水线与断线重连
  ├─ captionfeed/   字幕快照格式 v1（jsonl 录制与回放）
  ├─ desktop/       桌面应用核心（纯 Go）：单实例、开机自启、托盘可用性、渠道和密钥、语音输入、全局热键、历史，两套外壳共用
  ├─ internal/fakeportal/  测试用的假 GlobalShortcuts portal（只在私有会话总线上用）
  ├─ cmd/voxpipe/   命令行流水线
  ├─ plugin/          与语言无关的桌面插件 JSON 行协议
  ├─ plugins/         可选的字幕便笺、悬浮字幕、OSC 聊天框与协作连接
  ├─ cmd/voxdesktop/  Electron 外壳的 Go 子进程（经标准输入输出提供 desktop 核心）
  └─ shell/         桌面外壳（独立 Go 模块，隔离 cgo / GTK 依赖）：frontend/ 共用 TS 界面、wails/、electron/、test/ 沙盒测试（假托盘面板、假 portal、假识别服务）
```

---

## 文档

- [开发者文档](docs/dev/README.md)：接口说明与快速上手
  - [兼容接口（OpenAI / Anthropic）](docs/dev/compat.md)
  - [鉴权与令牌](docs/dev/auth.md)
  - [桌面插件](docs/dev/plugins.md)
  - [多人协作与翻译服务](docs/dev/collaboration.md)
  - [字幕快照格式（captionfeed v1）](docs/dev/captionfeed.md)
  - [自家网关协议](docs/dev/protocol.md)
  - [编写模型 driver](docs/dev/drivers.md)
