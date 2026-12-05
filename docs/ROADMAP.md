# Vox v2 路线图

> 最后更新：2026-12-05。本文件是全局路线的唯一记录；有决定落地或优先级变化时同步更新。

## 定位

Vox v2 是用 Go 写的**模型调用内核**：用一套统一契约对接各家 AI 模型（文本、实时双工语音、语音识别/合成、生图……）。同一颗内核既能跑在个人电脑上，也能部署成中继服务器。长期目标是成为别人也能在上面开发插件（含私有项目）的通用工具。

---

## 已拍板的决定

| 主题 | 决定 | 理由 / 备注 |
|---|---|---|
| 分层 | **内核**＝模型调用 + 网络连接（打洞、加密、机器身份）+ 中继；**第 3 层**＝接入内核的应用，彼此平级（Discord、VRChat、OBS、浏览器网页、我们自己的桌面 App）。「场景编排」归第 3 层。 | 内核只管「调模型、连机器」，场景逻辑不进内核。 |
| 扩展方式 | 只有两种：编译期注册的 driver；外部进程通过网关协议接入。**不做热加载脚本。** | 简单、可审计、跨平台一致。 |
| 内置 vs 插件 | 官方公开协议、代码量小的直接内置（VRChat OSC、OBS WebSocket）；非官方或脆弱的做外部插件。 | 不让脆弱依赖拖垮主程序发版。 |
| v1 归档 | 分支 `legacy/v1-rust`，标签 `v1-rust-final`；旧 Releases 标题加「[v1 Rust 旧版]」前缀。 | 新版不受旧项目束缚。 |
| 版本号 | 沿用 v0.x，第一个 Go 版本发 **v0.4.0**。 | Go 模块到 v2+ 要改 import 路径。 |
| 桌面 App 技术栈 | Wails v3.1 + React（gtk3 标签），内核进程内嵌入；音频用纯 Go Pulse 协议客户端；密钥存 Secret Service。 | 已在 M1 验证。 |
| 悬浮窗平台范围 | 只支持带 layer-shell 的 Wayland 桌面（KDE、Sway 等）；GNOME、X11 不支持。 | |
| 字幕样式 | 归一化成一份通用样式数据，只覆盖共性：排版、文字、背景、阴影/描边、动态、透明度。前端用成熟组件，不手搓。 | 同一份样式可复用到悬浮窗、OBS 字幕页等多个出口。 |
| 字幕显示层的边界 | 模型分句（一句话很长）不归显示层管，由上游负责；显示层只做底层支持和显示效果归一化。只抓共性，其余先记下不实现。 | 用户定的。 |
| 设置界面组件 | shadcn/ui（Base UI + Tailwind v4），React 19。 | |
| Discord 语音 | **不用 Bot**（2026-03 起 DAVE 端到端加密强制，Bot 收音基本坏了）。走 Vencord 插件路线，外部插件形式。 | 见待做 P3。 |
| 阿里云实时协议基准 | 以官方 Python SDK `dashscope/dashscope-sdk-python` 源码为准并跟踪提交；当前对照 v2.1.5。 | 官方文档常滞后于 SDK。 |
| 多轮对话建模 | 正确性不依赖状态，状态只用来提速：调用方默认送完整历史，一条消息一帧（`KindText` + 编码 `message`，JSON：role + 内容片段）；`Call.Thread` 是可选续接句柄，带句柄时只送新增消息，找不到时返回「请用完整历史重放」。句柄绑定租户与 profile。第一版不产生句柄。 | 照搬 Anthropic Message Threads 的思路；厂商自带续接时由 driver 转换，缓存只在中继场景有意义。 |
| 本机网关鉴权 | 本机令牌（首次启动随机生成，存 `~/.config/vox/token`，权限 600），客户端用 `Authorization: Bearer` 发送，也就是 OpenAI 客户端里填的 API Key；带 Origin 的浏览器请求只放行白名单，默认 `https://discord.com`（含 ptb / canary）。 | 令牌挡盗用；白名单让 Vencord 插件能读到响应。 |

---

## 已完成（均已推到 origin/main）

- **v1 归档**（commit 2009269）。旧 CI 和发版流程已删，新的还没建。
- **内核骨架**（commit ac81522）
  - `contract`：帧按 Kind 独立编号 seq，带微秒时间戳；Unary / ServerStream / Duplex 三种形态共用 `Model.Run`。
  - `queue`：Reliable 满了阻塞，Realtime 满了丢最旧。
  - `hub`：一对多分发；Reliable 订阅者跟不上就显式踢掉。
  - `engine`：Engine → Tenant → Session，`context` 级联取消。
  - `drivers`：echo、dashscope。
  - `gateway`：HTTP / WebSocket / WebRTC（Pion）。
- **M1 桌面 App**（commit 8605de0）
  - Linux 上两条流水线：「听进来」（抓指定程序的声音）、「说出去」（输出到虚拟麦克风）。
  - 用阿里云 livetranslate 实测通过，用户亲手验证。
  - 启动脚本 `app/run.sh`。
- **字幕显示基础层**（commit 3bbe0d9）
  - 悬浮字幕窗：Wails webview 窗口在 map 前套上 gtk-layer-shell，放在 overlay 层，点穿、不抢焦点。GNOME、X11 检测为不支持，开关置灰。
  - 样式数据 `app/captionstyle`：扁平 JSON，version 1；字段对齐 ASS（九宫格对齐 / Margin / `\fad`）、Google Cast TextTrackStyle（window / edgeType）和 CEA-708。
  - 共享渲染模块 `app/frontend/src/caption`：样式转 CSS、渲染、字幕条目管理，OBS 浏览器源可直接复用。
  - 设置界面换成 shadcn/ui，React 升到 19。
  - 验证在无头 sway 和无头 `kwin_wayland --virtual` 里完成；KDE 只验证了协议层（overlay 层、点穿），沙盒 KWin 拒绝截图，没有画面。

开发机：Ubuntu 26.04，KDE Plasma 6 Wayland，PipeWire 1.6；Go 1.27.4 在 `~/.local/go`。

---

## 进行中

- **对外兼容接口**（P1 第 4 项，独立对话）：OpenAI Chat Completions（`/v1/chat/completions` 含 SSE、`/v1/models`）+ 本机令牌 / Origin 鉴权已完成并真测（阿里云 + 官方 openai SDK），在分支 `feat/compat-chat-completions` 待合并。顺手修了错误帧 seq（输出序号改为从 1 起，0 = 未编号）和空输入 400。下一步：Responses → Anthropic Messages → Realtime WebSocket。
- **悬浮窗换原生 GPU 渲染的探讨**（类 GPUI 方案，独立对话，只讨论不改代码）。

---

## 待做（按优先级）

### P0 —— 让已有的东西能交到别人手里
1. **v0.4.0 发版通道**：新建 CI（构建 + `go test`）和 Release 流程，先只出 Linux 包。
2. **修已知小问题**（见下方「已知问题」中标 ★ 的项），尤其是两个实例互相清掉虚拟麦克风。
3. **KDE 悬浮窗真实画面确认**：沙盒 KWin 不给截图，只能由用户在自己桌面上开一次 App 看一眼（我们不在真实桌面上测试）。

### P1 —— 杠杆最大：让现有生态直接接入内核
4. **对外兼容接口**：OpenAI Chat Completions → OpenAI Responses → Anthropic Messages，再加 OpenAI Realtime 格式的 WebSocket。做完 Chat Completions，AlwaysTranslate（Vencord 文字翻译插件）就能直接接入。
5. **本机最小鉴权**：网关加本机令牌 + Origin 校验。和兼容接口一起上（方案见「已拍板」）。
6. **模型目录**：models.dev + LiteLLM 价格表，叠一张自维护的阿里云实时模型补充表。兼容接口的 `/v1/models` 依赖它。
7. **VRChat OSC、OBS 字幕页**：都内置、代码量小。OBS 浏览器源页面复用 `app/frontend/src/caption`，需要一条本地 HTTP/WS 推字幕的通道。
   - 前置：**字幕快照标准化格式**（现在是 Wails 事件的内部格式）。OBS 页、VRChat、外部插件都吃这份格式，它应当是网关协议的一部分（见开放问题 3）。

### P2 —— 摆脱单一厂商、扩到主流平台
8. **更多模型厂商**：OpenAI Realtime（openai-go）、Gemini Live（go-genai）。阿里云有 60 秒断连、免费额度用完等问题，需要替代。
9. **全局热键**（Wayland 下走 xdg-desktop-portal GlobalShortcuts）。
10. **MCP 控制**。
11. **Windows 平台**：音频采集、虚拟麦克风、悬浮窗都要另做一套。Discord 语音依赖它。

### P3 —— 跨机器与中继
12. **WebRTC 完整化**：cgo 调 libopus（PCM ⇄ Opus）、NACK 等拦截器、STUN/TURN。
13. **机器身份与配对、账号体系、官方中继**（账号管理、免费模型与额度、TURN 兜底）。
14. **Discord 语音**：复刻 `CalvBot/vencord-voicestreams` 思路（读 Discord 剪辑录制的共享内存，拿到每人独立 PCM + userId），在它的仓库里对接我们的接口。App 支持下载、装载插件。仅 Windows；用未公开接口、违反 ToS，因此只做外部插件，不进官方发行包。
15. **SteamVR 悬浮层**。

### P4 —— 以后再说
16. **浏览器客户端连中继**（需要 VPS）。
17. **移动端**：gomobile 编进安卓；iOS 等有开发者账号再说。

### 字幕显示层待补（已冻结：用户确认当前够用，不主动做，真遇到需求再捡）
- 逐行文字底色（Cast `backgroundColor`，和 window 是两层）
- edgeType 剩下的 RAISED / DEPRESSED
- 斜体
- 左右边距分开设
- 指定显示器
- 样式版本迁移逻辑（version 2 出现前做即可）
- 「说出去」条目的外观（现在只有一个「我：」标签）

（OBS 浏览器源和字幕快照格式已提到 P1 第 7 项。）

### 持续性工作
- 跟踪 dashscope Python SDK 的提交，协议变化及时同步到 driver。

---

## 开放问题（待和用户讨论）

1. **用法地图**：翻译放在哪一端做（倾向「谁有内核、谁需要，就在谁那里翻译」）；第三方自部署的各种变体；浏览器客户端。
2. **端到端加密范围**：模型厂商必然看到明文，加密只防中继。
3. **网关协议的稳定性承诺**：外部插件通过网关协议接入，一旦有第三方在上面开发，它就是公开 API。需要在 v0.4.0 前决定是否加协议版本号、哪些部分算稳定。字幕快照格式应一并纳入。

---

## 已知问题

- 上游返回 4xx（如透传了非法参数）仍映射成 502；兼容接口的 finish_reason 一律是 stop（driver 拿不到上游真实原因）。
- 阿里云约 60 秒没有语义结果就断开，靠退避重连兜底；长时间运行未验证。
- 3.5 模型（指定源语言时用）免费额度已用完。
- ★ 同时开两个 App 实例会互相清掉对方的虚拟麦克风。
- ★ PipeWire 重启后不会自动恢复。
- 排查参数 `-listen` 自动开始时，前端面板显示「未开始」，但字幕照常出。
- 原文字号小又开描边时笔画发糊——样式本身的结果，不做特调。
