# Vox v2 路线图

> 最后更新：2026-12-07。本文件保持精简，只记录当前有效的边界、真实状态、下一阶段唯一主线，以及明确暂不做的范围。

## 定位

Vox v2 是一个用 Go 写的**模型调用内核**，配合一个 **Linux 桌面实时翻译 App**（Wails v3 + React）。
核心价值先落在**单机真实可用**：听懂别人、让别人听懂我、以及通过标准兼容接口让外部工具/插件接入同一颗内核。

---

## 核心边界（现行有效）

| 主题 | 决定 |
|---|---|
| 模块边界 | ① **内核**（`contract`/`engine`/`drivers`/`gateway`）只懂模型、帧、会话和接口，不知道具体使用场景和第三方应用；② **App**（`app/`）懂使用场景（听懂别人 / 让别人听懂我）和系统音频/悬浮窗/VRChat 接入，不写死厂商；③ **第三方应用**不知道 Vox，靠系统能力（按程序采集、虚拟麦克风、悬浮窗）或公开协议（VRChat OSC）对接；④ **外部程序/插件**只认内核接口。 |
| 扩展方式 | 仅两种：编译期注册 driver；外部进程通过网关接口接入。不做热加载脚本，不做 MCP。 |
| 兼容接口稳定性 | 承诺 OpenAI（Chat / Responses / Realtime / Realtime Translations / Transcription）、Anthropic（Messages / Models）兼容接口与字幕快照格式 `captionfeed v1` 稳定；自家网关协议（`/v1/ws`、`/v1/rtc`、`/v1/unary`、`/v1/stream`）为 `0.1 experimental`。 |
| 桌面技术栈 | Wails v3.1 + React 19 + shadcn/ui（Linux `gtk3` 标签）；内核进程内嵌入；音频为纯 Go Pulse 协议客户端；密钥存 Secret Service 钥匙串。 |
| 字幕出口 | 只出**桌面悬浮窗**（webview + Wayland `gtk-layer-shell` overlay 层，仅支持 KDE/Sway 等带 layer-shell 的 Wayland，不支持 GNOME/X11）和**本地字幕网页**（共享同一套前端显示引擎）。不写原生渲染器，不做游戏注入或 SteamVR 面板。 |
| 本机接口与节点入口 | 本机网关默认监听 `127.0.0.1:8080`，凭 `~/.config/vox/token`（600）鉴权，供本机插件/客户端使用；节点入口（默认关，8787 端口）只用于经主人允许的机器借用模型，被借方只用本机自己的模型，不再往外转发。 |
| v1 归档与版本号 | v1 已归档于分支 `legacy/v1-rust` / 标签 `v1-rust-final`。Go 新版沿用 `v0.x`，首个发版为 **v0.4.0**。 |

---

## 当前真实状态（诚实区分真测与未真测）

### 已有且经真机 / 真实环境验证的部分
- **内核骨架 + 阿里云实时翻译基本闭环**：`contract`/`queue`/`hub`/`engine`、PipeWire 按程序采集 + 虚拟麦克风、阿里云 livetranslate 实测跑通（M1 用户亲测）。
- **字幕显示引擎与 9 个预设**：`captionstyle` v2 + 解耦前端引擎 + 录制回放观看平台（`app/view.sh`），在无头 Sway 真悬浮窗跑过 60fps 压测，已确定继续用 webview。
- **App 启动健壮性、音频断线重连、全局热键（KDE Portal）、VRChat OSC、CI 与草稿发版流程**：均已实现并在沙盒或 CI 验证。

### 已有代码、但**尚未真测 / 尚未真机看过**的部分
- **阿里云欠费阻塞**：账号欠费导致近期新增的 Responses / Messages 成功路径、Realtime 翻译接口、计费钩子、dashscope ASR（5 种接口）均只靠 `echo` 或单测验证，**未用真密钥跑通**。
- **OpenAI / Gemini driver**：仅对照官方 Python SDK 抓包和文档实现，**从未用真 API 跑过一次**。
- **App 界面近期多轮改动**：包括「模型多厂商管理」「接口与节点入口」「借用其他电脑模型」「主界面 + 设置两层收敛」——**仅通过编译与单测，尚未在真 KDE 桌面上实际打开验证**。
- **跨机器借用模型**：`stream`（身份/凭证/撤销/WS/RTC 通道）、`node`、`drivers/node`、`gateway/nodegw`、`app/nodeentry`、`app/borrow` 仅在单机 loopback 下用 `echo` 验证过，**从未跨两台真机或真 NAT 测试**。

---

## 当前唯一主线：跑通真机闭环并发布 v0.4.0

在完成以下真机闭环之前，**不再扩张跨机器协议或新子系统**：

1. **真桌面验货（KDE Wayland）**
   - 在真实 KDE 桌面启动当前 `vox-app`，检查收敛后的两层界面（主界面「听懂别人 / 让别人听懂我」+ 设置页）、悬浮字幕真机画面与帧率、全局热键授权弹窗。
   - 修复真机暴露出的实际界面和交互问题。
2. **真模型 API 闭环验证**
   - 恢复至少一家可用真模型密钥（阿里云续费，或接入 OpenAI / Gemini 密钥），实跑两条主流水线（听懂别人 / 让别人听懂我）以及兼容接口成功路径与计费统计。
   - 核实并修掉文档/SDK 推测和真实上游行为不一致之处。
3. **VRChat 真机验证（可选）**
   - 在真实 VRChat 中确认 OSC 聊天框节流间隔与中文行数表现。
4. **发布 v0.4.0**
   - 打 `v0.4.0` 标签走 `.github/workflows/release.yml` 产出 Linux 发行包并验收。

---

## 后续阶段（v0.4.0 之后按实际需求排）

- **完善 OpenAI / Gemini / 阿里云 ASR 实测**：拿到密钥后逐项核对 `drivers/openai`、`drivers/gemini`、`drivers/dashscope/asr.go` 中标注的不确定项。
- **Windows 平台与 Discord 语音插件**：等接入 Windows 真机环境后推进（WASAPI 进程回环 + VB-CABLE + 置顶悬浮窗；Discord 走独立 Vencord 外部插件）。
- **OBS 本地字幕网页**：有直播/录屏需求时复现同一套前端字幕显示引擎即可。
- **外部插件共性需求**：如 `dictate` 提出的悬浮窗显示外部插件实时文字，待有多个外部接入方提出同类需求时统一抽象进内核/网关。

---

## 明确暂不做 / 已清理冻结（避免再次跑偏）

以下内容已从当前主线剥离或明确冻结，除非出现真实且无法回避的用户场景，否则不重启：

- **多节点分布式字幕路由网（A→B 推字 / 拉流 / 三段延迟选路 / 中继委托链 / 12 小时续期 / 限流器）**：已清理。相对模型 1.8 s 耗时，网络拓扑收益极小，复杂度却呈指数膨胀；且 App 尚无跨机器真机闭环。
- **通用 Pub-Sub 加密流广播（`stream.Host` / `Publication` / 后量子密钥信封 / `cmd/voxstream`）**：已清理。当前产品没有「陌生观众加密流广播」场景；`stream/` 仅保留实际在用的机器身份、能力凭证、撤销名单和 `Conn` 传输层。
- **官方中继服务、账号与登录、托管密钥、免费额度、网页客户端、TURN 兜底、MCP 控制、原生字幕渲染器 / 游戏内注入**。

---

## 已知限制（真实未解决项）

- **跨机器借用模型（当前冻结）**：App 仅支持直连明文 `ws://IP:8787`（不支持牵线穿 NAT、无 TLS 通道绑定、无最低安全等级界面开关），跨不可信网络勿直接使用；改密钥或借用列表时若有进行中会话会拒绝修改。
- **兼容接口**：暂不支持图片输入、工具调用（`tools`）、`/v1/messages/count_tokens`；`/v1/realtime` 未发 `turn_end` 的 driver 依赖 1 秒静默兜底。
- **音频与平台**：仅支持 Linux PipeWire/PulseAudio 与带 layer-shell 的 Wayland；没有独立显卡时需关闭 WebKit 硬件加速（自动检测 `/dev/dri/renderD*`，可用 `VOX_OVERLAY_GPU=never` 强制）。
- **阿里云模型**：约 60 秒无语义结果时服务端会断开（靠自动重连兜底）；3.5 指定源语种模型免费额度已耗尽。
