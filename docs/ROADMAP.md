# Vox v2 路线图

> 最后更新：2026-12-06。本文件是全局路线的唯一记录；有决定落地或优先级变化时同步更新。

## 定位

Vox v2 是用 Go 写的**模型调用内核**：用一套统一契约对接各家 AI 模型（文本、实时双工语音、语音识别/合成、生图……）。同一颗内核既能跑在个人电脑上，也能部署成中继服务器。长期目标是成为别人也能在上面开发插件（含私有项目）的通用工具。

---

## 已拍板的决定

| 主题 | 决定 | 理由 / 备注 |
|---|---|---|
| 边界（谁认识谁） | 按「每一块不许知道什么」划，五条线：① **内核**不知道任何使用场景和任何第三方应用，只懂模型、帧、会话、机器、凭证；接口（兼容接口、自家协议）是内核的一部分；模型在本机调还是在别的机器上调，只有内核知道。② **App** 不写死模型厂商，也不选在哪台机器上调；可选的模型和路线由内核告诉它。App 懂的是使用场景（听懂别人、让别人听懂我）和怎么接上各个第三方应用。③ **第三方应用**不知道 Vox：要么用系统手段从外面接（按程序采集、虚拟麦克风、悬浮窗），要么用它公开的接口（VRChat OSC）。④ **外部程序**（跑在第三方应用里的插件如 Vencord、OpenAI 等客户端、第三方平台）只认内核接口，不碰内核内部，也不碰 App。⑤ 内核里**只有 driver 认识模型厂商**，会话、排队、网关都不知道背后是谁。我们的桌面 App 和 Discord、VRChat 平级：大家在第三方应用里交流，不是两个 Vox 之间交流。 | 用户 2026-12-06 认可（取代原「内核 + 第 3 层」两层说法；层数之争来自把「谁认识谁」和「跑在哪」混成一张图）。这是逻辑视图，「跑在哪」见「部署形态」。 |
| 扩展方式 | 只有两种：编译期注册的 driver；外部进程通过网关协议接入。**不做热加载脚本。** | 简单、可审计、跨平台一致。 |
| 内置 vs 插件 | 官方公开协议、代码量小的直接内置（VRChat OSC、OBS WebSocket）；非官方或脆弱的做外部插件。对用户是同一张「能接上哪些应用」的列表，下载即用；代码分在两处，是因为插件往往必须跑在对方应用里面（Vencord 跑在 Discord 里）。 | 不让脆弱依赖拖垮主程序发版。 |
| v1 归档 | 分支 `legacy/v1-rust`，标签 `v1-rust-final`；旧 Releases 标题加「[v1 Rust 旧版]」前缀。 | 新版不受旧项目束缚。 |
| 版本号 | 沿用 v0.x，第一个 Go 版本发 **v0.4.0**。 | Go 模块到 v2+ 要改 import 路径。 |
| 桌面 App 技术栈 | Wails v3.1 + React（gtk3 标签），内核进程内嵌入；音频用纯 Go Pulse 协议客户端；密钥存 Secret Service。 | 已在 M1 验证。 |
| 悬浮窗平台范围 | 只支持带 layer-shell 的 Wayland 桌面（KDE、Sway 等）；GNOME、X11 不支持。 | |
| 字幕样式 | 归一化成一份通用样式数据，只覆盖共性：排版、文字、背景、阴影/描边、动态、透明度。前端用成熟组件，不手搓。 | 同一份样式可复用到悬浮窗、OBS 字幕页等多个出口。 |
| 字幕渲染方向 | 我们只出两个出口：**桌面悬浮窗**（webview + layer-shell overlay 层，盖得住全屏窗口；将来 Windows 置顶窗口）和**本地字幕网页**（同一个显示引擎，即 OBS 字幕页）。游戏内、VR、Steam Deck 游戏模式、直播这些地方，交给已有的成熟悬浮工具（如 VR 里的 WayVR、XSOverlay，直播的 OBS）从外面挂我们的窗口或网页（边界第 3 条）。**不写原生渲染器，不做注入式游戏内悬浮层，不做 SteamVR 面板。** | 用户 2026-12-06 指出「已立好的方式不手搓、测不了的不排」，据此改，取代原「原生渲染器 + 游戏内注入层 + SteamVR」：那套照 Windows 独占全屏的思路定，在 Linux Wayland 上没有独占全屏（KWin 维护者确认 overlay 层盖得住全屏窗口）；VR 和 Deck 用户都没有、也测不了；自己写渲染器和注入是手搓，还会让显示引擎分成两套。 |
| 语言与框架 | 按最合适的定。项目是迁移功能，不是迁移语言框架。 | |
| 先定显示体验，再定渲染实现 | 字幕「怎么显示、怎么动」做成可配置能力 + 预设，按使用场景选；靠录真实数据 + 本地回放观看平台让用户看效果、调预设；Claude 只负责给显示行为分类、准备差异明显的变体。v1 的显示行为和代码、文档都不参考。 | 动态效果没法靠截图或程序判断。见 P1「字幕显示体验」。 |
| 字幕显示层的边界 | 模型分句（一句话很长）不归显示层管，由上游负责；显示层只做底层支持和显示效果归一化。只抓共性，其余先记下不实现。 | 用户定的。 |
| 设置界面组件 | shadcn/ui（Base UI + Tailwind v4），React 19。 | |
| Discord 语音 | **不用 Bot**（2026-03 起 DAVE 端到端加密强制，Bot 收音基本坏了）。走 Vencord 插件路线，外部插件形式。 | 见待做 P3。 |
| 多轮对话建模 | 正确性不依赖状态，状态只用来提速：调用方默认送完整历史，一条消息一帧（`KindText` + 编码 `message`，JSON：role + 内容片段）；`Call.Thread` 是可选续接句柄，带句柄时只送新增消息，找不到时返回「请用完整历史重放」（HTTP 409）。句柄绑定租户与 profile。第一版不产生句柄。 | 照搬 Anthropic Message Threads 的思路；厂商自带续接时由 driver 转换；缓存只能放在调模型路上的节点（见「加密范围」）。 |
| 本机网关鉴权 | 本机令牌（首次启动随机生成，存 `~/.config/vox/token`，权限 600），客户端用 `Authorization: Bearer` 或 `x-api-key` 发送（即 OpenAI / Anthropic 客户端里填的 API Key）；带 Origin 的浏览器请求只放行白名单，默认 `https://discord.com`（含 ptb / canary）。 | 令牌挡盗用；白名单让 Vencord 插件能读到响应。 |
| 部署形态 | 都是**节点**：节点 = 内核 + 能被连的接口。**用户节点**（桌面 App、移动端）人在哪它在哪，在路由器后面，只接名单里的机器，不替不认识的人路由、不托管流，但照样能调模型、能把字推出去；两台互相允许的用户节点不靠中继也要能通（局域网 / 公网直连，否则牵线后 WebRTC 点对点）。**中继节点**可选：① 牵线，只转交连接信息，看不到明文；② 整段更快或要扇出时当调模型的那台，拿到字直接推给接收方。两种节点不是两张网，用法有重叠。**带界面的节点**：桌面 App（内核进程内嵌 + App 全部），以后移动端也是。**不带界面的节点**：内核程序 `cmd/vox`；放在服务器上一直开着，就是常开节点（以前叫中继），第三方自部署同理。**网页**不是节点，是连某个节点的客户端（暂缓）。所有节点默认只让本机连；别的机器要凭机器凭证、经节点主人明确允许才能连。不做谁都能加入的开放节点网：借别人的节点调模型用的是对方的密钥和额度，经别人的节点调模型对方能看到明文。常开节点的主要用处：帮路由器后面的节点交换连接信息、点对点连上；用它自己的密钥或免费模型替别人调。官方中继 = 我们自己运营的常开节点 + 账号、额度等，属于产品 / demo，这一期不做。 | 用户 2026-12-06 定（同日去掉 TURN 兜底、账号、官方服务、网页客户端；同日定「桌面 App 就是节点」；同日晚定过「两张网：用户节点只当两端、中继在路上」，同日深夜撤回：它让用户节点不能调模型往外推字，后面整条「拉」的设计都从这里来；现在的用户节点 / 中继节点分工随「A 说的话到 B 看到的字」一起由用户 2026-12-07 确认）。 |
| 桌面 App 开接口 | 桌面 App 作为节点开接口，默认只听本机：Vencord 等插件、OBS 字幕页都从这里连，不用另跑 `cmd/vox`。让别的机器连进来要主人在 App 里明确允许，并凭机器凭证。 | 用户 2026-12-06 定，取代原「桌面 App 不开对外接口」（当时没有使用场景；现在插件、OBS 字幕页、替别人调模型都是场景）。 |
| 阿里云实时协议基准 | 以官方 Python SDK `dashscope/dashscope-sdk-python` 源码为准并跟踪提交；当前对照 v2.1.5。 | 官方文档常滞后于 SDK。 |
| 没有密钥的厂商怎么验证 | 只有阿里云有真密钥。其他厂商的 driver 不靠真调用验证，而是对照厂商自己发布的东西：官方 SDK 发出的请求字节、官方文档里的事件样例；每个 driver 标「真测过 / 仅对照文档」。我们自己的对外接口（兼容层、网关）用官方客户端 SDK 打 echo driver 真测，不需要任何密钥。 | 后续会接很多我们没有 API 的模型。 |
| MCP | 不做。MCP 是让 AI 助手发现、调用程序能力的标准，只有调用方是 AI 助手时才有用；Vox 的使用者里没有 AI 助手：插件是普通程序，照开发者文档直接连内核接口，多一层 MCP 什么也不多；Vox 的主要数据是实时音频流和字幕流，也不适合 MCP 一问一答的调用。原路线图里的「MCP 控制」（让助手操作 App）用户确认不需要。 | 用户 2026-12-06 定。以后真有 AI 助手要当 Vox 的使用者再拿出来想。 |
| 接口稳定性承诺 | 先只承诺「兼容接口（OpenAI / Anthropic 格式）+ 字幕快照格式（captionfeed v1）」稳定；自家网关协议（/v1/ws、/v1/rtc 等）标为试验，做中继时可能还要改。加协议版本号，配开发者文档（已落地：自家协议 0.1，文档在 `docs/dev/`）。 | 用户 2026-12-06 同意。兼容接口跟着上游格式走本来就稳；自家协议后面大概率要动。 |
| 产品定位：应用端和网页端 | 装不装应用差别尽量小：网页端也能用，只是少一部分功能（拿不到本机音频、虚拟麦克风、悬浮窗等），能做的都做。 | 用户 2026-12-06 定。 |
| 模型费用 | 两条都有：用户自己填密钥直连厂商；或经别的机器上的内核（中继）调，由那台机器用它自己的密钥或免费模型。官方中继托管密钥、免费额度、多地部署属于官方服务，这一期不做；中继拿用户自己的密钥代调先不做，延迟和安全上确实有好处再说。 | 用户 2026-12-06 定。 |
| 登录 | 只有官方服务才要登录；自己填密钥、本机调模型、连自己或朋友的内核都不用登录。账号与登录归官方服务，这一期不做。 | 用户 2026-12-06 定。 |
| 自家服务器防滥用 | 官方服务器上的任何功能都要登录；自部署的内核由部署者自定。属于官方服务，这一期不做；这一期只做内核侧的凭证鉴权、限频、限连接数的钩子。 | 用户 2026-12-06 同意；同日定官方服务不在这一期。 |
| 多人互通的底层原语 | 机器身份 + 能力式凭证（可往下分、可绑定持有者）+ 节点之间的会话通道（调模型、送字都走它，凭证决定能做什么）。**流**（发布 / 订阅、一个纪元密钥给所有订阅方）只用来给不认识的观众广播（以后的网页观看、OBS 页）：能往流里写就能解整条流，不能当认识的人之间的收件箱。房间、好友、网页观看、第三方接入都是在这些上面拼出来的用法（归 App 或外部程序），不进内核。 | 用户 2026-12-06 同意「底层不替上层选房间还是好友」。原写「只做流 + 凭证」，按它把 A 的字放进 A 名下的流、B 去订阅，方向就反了（见「A 说的话到 B 看到的字」）；2026-12-07 随那一行一起改。 |
| 跨机器调模型与选路 | 对发起的那台内核来说，别的节点（中继、朋友的 App、自己的另一台电脑）是又一个模型上游。按延迟选（一个 driver，和阿里云、OpenAI 并列），凭机器身份 + 凭证连上去。「谁来调模型、走哪条路」按实测延迟在这些上游里选，选法可替换、不写死；每个上游带安全等级（直连厂商 / 经自己的节点 / 经别人的节点，对方能看到明文），用户可设最低等级。App 不感知。**路由只由发起的那台选**：被借的节点替别人调只用自己的密钥和免费模型，不再转给它借来的机器，对外也只列这些。 | 用户 2026-12-06 定：常开节点的主要职责不是直连失败兜底；谁来调按延迟选、每条路分安全等级、不写死。同日定「被借的那台不再转」：转出去等于替发起方选路、把内容交给发起方没允许过的机器，安全等级也报不准，多台互相借时还会绕圈。同日晚加过「只管只有一端的情况、A 的字到 B 另走一张网」的范围句，同日深夜撤回（把「谁来调」和「字送到谁」拆成了两套路由）；A 的字到 B 怎么并进同一套选路见「A 说的话到 B 看到的字」。 |
| A 说的话到 B 看到的字 | **谁连厂商，字就回到谁那里**，所以先定由谁调（记 X），再由 X 把字**推**给接收方。B 的 Vox 是 A 说话流水线的又一个输出，和虚拟麦克风、VRChat 聊天框并列。**候选三种**：X = A（默认，不用中继，A 经节点连接推给 B）；X = 中继 R（A 的声音给 R，R 调，直接推给 B、C、D，不绕回 A）；X = B（A 把声音交给 B，B 在本机调）。A → B 和 A → R 的声音是同一种帧。**选法**和「跨机器调模型与选路」是同一套：先过硬约束（密钥 / 额度只决定是不是候选；最低安全等级；被借的那台只用自己的模型），再取整段最短 T(X) = A 的声音到 X + X 出第一个字 + X 的字到 B，多个接收方时最后一段取最慢的，在 X 扇出。**放行由接收方定**：B 在已有的节点名单上给 A 开「可以给我送字」，没有邀请码；替 A 推的中继不用在 B 的名单里，B 按「字是谁的」（凭证根层绑定的 A）判断。**走节点会话通道，不走流**：X = A 时 A 凭 B 签的凭证连 B；X = R 时 A 把它往下分成短期、只能送字、绑定 R 的一张，加 A 签的来源证明交给 R。**语种由接收方定**：B 在自己那边选要看的语种，X 按各接收方的语种扇出，同语种的合成一路（这一条还没实现，现在 B 看到的是 A 选的语种）。 | 用户 2026-12-07 确认（「可定」）。来自一份外部根因审查：之前按「拉」做（字进 A 名下的流、A 发邀请码、B 轮询中继），根子是把「只做流 + 凭证」「用户节点只当两端」写进了已拍板，后面一直当前提。语种归谁用户说不算大决策、由我们定，按「放行和看什么都由接收方定」定为 B 选。实现见「已完成」的「A 说的话推给 B（第二版）」。 |
| 加密范围 | 按「这一方要不要看内容」分，不按「是不是中继」分。**调模型路上的每个节点都看得到明文**：被调的节点用自己的密钥或免费模型调厂商，得解开；它不再转给下一个节点（替别人调只用本机自己的模型，路由只由发起的那台选），所以安全等级如实；这由安全等级告诉用户（直连厂商 / 经自己的节点 / 经别人的节点）。**不调模型的中间方只看到密文**：牵线的常开节点只转交 SDP，点对点连上后调用握手绑了双方 DTLS 指纹，它偷换就对不上；转发流的中继只拿到逐帧加密的帧，没有流密钥解不开。厂商必然看到明文。多轮对话的历史缓存（`Call.Thread`）只能放在看得到明文的节点上，而这正好就是调模型路上的节点，所以没有「要缓存却看不到明文」的角色；纯转发的通道（如以后的 TURN）转发的是到对端节点的加密连接，缓存仍在对端。 | 2026-12-06 核对代码后关掉开放问题第 2 条：原问题假设「客户端连中继、中继再转给别人调」，现在的设计里没有这种角色。节点之间用 `url` 直连时走明文 ws 就没有加密，跨网络要用 wss（见已知问题）。 |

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
  - 样式数据 `app/captionstyle`：扁平 JSON，version 1，分排版、文字、底板、边缘、动态、透明度几组；动态字段的默认值是初版占位。
  - 共享渲染模块 `app/frontend/src/caption`：样式转 CSS、渲染、字幕条目管理，OBS 浏览器源可直接复用。
  - 设置界面换成 shadcn/ui，React 升到 19。
  - 验证在无头 sway 和无头 `kwin_wayland --virtual` 里完成；KDE 只验证了协议层（overlay 层、点穿），沙盒 KWin 拒绝截图，没有画面。

- **CI 与发版流程**：`ci.yml`（内核 + Linux App 的构建 / vet / test，push main 和 PR 时跑）；`release.yml`（推 `v*` 标签构建 `vox` + `vox-app` 打包成 tar.gz，建草稿 Release；手动触发只试跑构建）。两者都已在 GitHub 上跑通。
- **App 启动健壮性**（分支 fix/app-startup，已合并）：连不上音频服务也照常启动，界面顶部提示「音频服务不可用」，服务出现后自动连上；没有 session D-Bus 时跳过单实例锁照常启动；第二次启动时把启动器给的激活令牌（`XDG_ACTIVATION_TOKEN` / `DESKTOP_STARTUP_ID`）转交首实例，Wayland 下能把已有窗口叫到前面。单实例锁、无音频启动、激活都在 bwrap 隔离的无头 sway 沙盒里真测过。
- **OpenAI 兼容接口 + 本机鉴权**（分支 feat/compat-chat-completions，已合并）：`/v1/chat/completions`（含 SSE、include_usage）+ `/v1/models`；`model` = Vox profile 名。阿里云 + 官方 openai Python SDK 实测。顺手修了错误帧 seq（输出序号从 1 起，0 = 未编号）和空输入 400。
- **兼容接口（续）+ 目录接入 `/v1/models`**（分支 feat/compat-more）：`openaigw` 改名 `gateway/compatgw`，三种格式共用一条「请求 → 契约 Call → 响应」通路（`compat.go`），各格式只写解析和写回。`/v1/responses`（含流式事件；`previous_response_id` → `Call.Thread` → 409「请用完整历史重放」，`store` 一律回 false）、`/v1/messages`（Anthropic，含 SSE；令牌认 Bearer 和 `x-api-key`）。会改变语义的参数（tools、多候选、logprobs、图片、thinking/reasoning、json_schema 输出……）一律 400；Chat Completions 只拦 tools / n / logprobs / 音频输出，其余参数原样透传给 driver（上游不认会回 400，现在能如实映射）。`/v1/models` 按 profile 的 `Spec.Upstream`（新增契约字段，dashscope 按地域填 `alibaba-cn/…` / `alibaba/…`）查目录，附上下文、最大输出、模态、价格（含分档）、发布日期、状态。官方 openai / anthropic Python SDK 实测：鉴权失败、不支持参数、previous_response_id、未知模型、`/v1/models` 全过；**成功路径因阿里云账号欠费（Arrearage）未能真测**，只用 echo 验证了两个 SDK 能解析非流式和流式事件结构。
- **音频稳定性**（分支 fix/audio-robustness，已合并）：单实例锁（Wails SingleInstance）+ 虚拟设备按主人清理；PipeWire 断线自动重连并重建设备与采集，中断时流水线显示「音频服务中断，正在恢复」，30 秒未恢复就报错停止；修了重启后流被接错设备的时序问题。在私有 PipeWire 沙盒真测（`VOX_AUDIO_SANDBOX=1` 才跑，`-p 1` 串行）。
- **模型目录**（`catalog/`）：models.dev + LiteLLM 合并成 230KB 嵌入快照（18 家 588 个模型），叠 50 条按阿里云官方计价页核对过的实时模型补充表（2026-12-06）；`go generate` 重新生成。价格按计价项分开（token / 字符 / 秒 / 会话时长 / 张 / 次），`CostUsage` 遇到未定价的计价项报错而不是记 0。
- **字幕录制 + 观看平台**（分支 feat/caption-ux-platform，已合并）：字幕快照正式格式 `app/captionfeed`（jsonl：首行头 + 每行 `{t, stream, id, role, ref?, text, final}`，不含显示信息）；`voxpipe -file` 把音频文件直接喂给 driver 录制，App 加开发参数 `-record`；`app/view.sh` 起本地回放页（只听 127.0.0.1），9 个第一轮变体并排同步播放，打分存 `app/recordings/ratings/round-1.json`。样例 `app/recordings/samples/game-night`（qwen3.8，87 秒两路）。

- **兼容接口补齐**（分支 feat/compat-more，已合并）：`gateway/openaigw` 改名 `gateway/compatgw`，三种格式共用一层转换。新增 OpenAI Responses（`previous_response_id` → 409 请重放，`store` 回 false）、Anthropic Messages（SSE，`x-api-key` 与 Bearer 都认本机令牌）；`/v1/models` 带目录里的上下文、模态、价格（契约新增 `Spec.Upstream`）。tools、图片、reasoning 等不支持的参数一律 400，不再悄悄透传。
- **VRChat 聊天框**（分支 feat/vrchat-osc，已合并）：默认关闭；开启后默认只发「说出去」的定稿译文，`/chatbox/typing` 跟随说话状态；两条之间至少 2 秒，间隔内的句子合并，超 144 字按标点切分。设置页新增「VRChat」标签。真 UDP 收包测试 + 回放真实录制验证。

开发机：Ubuntu 26.04，KDE Plasma 6 Wayland，PipeWire 1.6；Go 1.27.4 在 `~/.local/go`。

- **计费钩子**（已合并）：`contract.Usage` 的字段和目录计价项一一对应（token 总数 + 缓存/音频/图片/思考细分、音视频秒数、会话秒数、字符、张、次），老 driver 不用改。每次调用结束（正常、出错、取消、没启动就回收）`Hooks.SessionEnd` 的 `Stats` 带累计用量和按目录算好的 `Cost`；算不出时 `Cost.Err` 是 `catalog.ErrNotPriced`（没有上游 / 目录没有 / 没价格 / 有用量的计价项没定价）或 `engine.ErrNoUsage`（driver 没报用量），不记 0。`engine.New(hooks, engine.WithCatalog(c))` 可换目录。dashscope：兼容接口填缓存命中、思考 token；实时翻译按文档取累计用量的音频 token 细分（输入 text_tokens 文档写明不计费，补充表记 Input 0）。兼容接口三种格式的 usage 从新结构取。**只对照了官方 SDK 源码和文档样例**，阿里云欠费没能真测；整条链路用 echo（配置里写死上游和用量）+ 官方 openai / anthropic SDK 真测。
- **OpenAI Realtime 兼容接口**（已合并）：`GET /v1/realtime?model=<profile>`，一条 WebSocket = 一个 Duplex 会话，事件对照 openai-python 3.65 的 GA 类型。Vox 会话推迟到第一段音频 / 第一次 response.create 才打开（Params 打开时定死，客户端惯例先发 session.update）；driver 参数走 `?params=`，`voice` / 识别语种映射成 `voice` / `source_language`，instructions 作为 system 消息帧。断句两种模式：server_vad（默认，音频直接流给模型，模型一出声网关就开 response）和 `turn_detection: null`（音频攒在网关，commit 成条目，response.create 才送进模型）。字幕快照转成增量：原文 → `input_audio_transcription.*`，译文 → `output_audio_transcript.*`。工具、图片 / 音频条目、out-of-band response、VAD 调参、G.711、条目删除 / 截断等一律回 error 事件。浏览器传令牌认 OpenAI 的子协议 `openai-insecure-api-key.<令牌>`（服务端只回选 `realtime`）。实测：官方 openai Python SDK（文本、server_vad 音频 24k→16k→24k 往返相关 1.0000、手动 commit 逐字节一致、错误令牌 401、不支持事件 / 参数）和 openai-node 的 OpenAIRealtimeWebSocket（Node 22 原生 WebSocket，即浏览器连法）打 echo 全过；脚本在 `gateway/compatgw/testdata/`。
- **OpenAI / Gemini driver**（已合并；**仅对照文档 / SDK，未真测**）：不用官方 Go SDK，直接写 WebSocket（沿用 coder/websocket，零新依赖；两个 SDK 一起会多拉约 300 个包，genai 还另带 gorilla/websocket + grpc；协议对照 Python SDK 和文档，与 dashscope 的做法一致）。`openai`：实时翻译走专用的 `/v1/realtime/translations`（24 kHz 进出，200 ms 一块，session.close → session.closed 收尾，原文 / 译文字幕按句切分），实时对话走 GA `/v1/realtime`（server_vad，文本 / message 帧 → conversation.item.create，打断 → response.cancel，response.done 的用量含缓存 / 音频细分），其余模型走 Chat Completions。`gemini`：Live API BidiGenerateContent（16 kHz 进 24 kHz 出，`x-goog-api-key` 头），对话模型和 `*translate*` 模型（translationConfig）共用；建连前排队的 system 帧并进 setup.systemInstruction。两家都填 `Spec.Upstream`（`openai/…`、`google/…`），目录能查价。验证：`drivers/testdata/sdk_capture.py` 把 openai-python 3.65 / google-genai 3.7 指向本地假服务器录下握手和消息（`drivers/*/testdata/sdk_*.json`），Go 测试让 driver 连同样的假服务器逐项比对（路径、鉴权头、每条消息；Gemini 先统一键的大小写——SDK 发 snake/camel 混写，我们按官方 WebSocket 文档发 lowerCamelCase）；服务端事件用官方 API 参考 / SDK 测试里的样例回放，出处写在每条旁边。
- **轮次结束信号 + 结束原因 + 上游错误分类 + 实时翻译接口**（已合并）
  - 契约新增控制帧 `turn_end`（`contract.TurnEnd`：reason = stop / length / content_filter / interrupted / error，附上游原始码和说明）：driver 在一轮输出的最后一帧之后发，Unary / ServerStream 只发一次，Duplex 每轮一次。dashscope：兼容接口按 finish_reason（流式等到 [DONE]；已出字后被内容审核拦下按 content_filter 收尾），livetranslate 按每个 response.done 的 status / status_details；echo：一次性问答发一次（参数 max_tokens 按字符截断时报 length），Duplex 每回一个纯文本帧发一次、回送打断后发 interrupted。
  - 契约新增 `contract.UpstreamError`（Class + 上游状态码 + 厂商错误码）：dashscope 按官方 SDK 的 `_WIRE_TO_PUBLIC` 归类（Arrearage / AccessDenied → 403，InvalidApiKey → 401，InvalidParameter → 400，DataInspectionFailed → 400，Throttling* → 429，Model.NotExist → 404，上游 5xx → 502），网关据此回状态码并原样带上厂商错误码。
  - 兼容接口如实填结束原因：Chat `finish_reason` stop / length / content_filter；Responses `status` completed / incomplete（`incomplete_details.reason` max_output_tokens / content_filter，流式最后一个事件是 `response.incomplete`）；Messages `stop_reason` end_turn / max_tokens / refusal。`/v1/realtime` 收到 turn_end 立即结束 response（completed / incomplete / cancelled turn_detected / failed），没发过 turn_end 的 driver 保留 1 秒兜底。
  - `GET /v1/realtime/translations`（OpenAI 实时翻译）：session.update（目标语种、原文开关）、session.input_audio_buffer.append、session.close → session.closed；输出 session.output_audio.delta / output_transcript.delta / input_transcript.delta；其余事件回 error。鉴权（含子协议）和重采样与 `/v1/realtime` 共用。
  - 真测：官方 openai Python SDK 3.65（chat / responses 的截断与正常结束、Realtime turn_end 后 response.done 1 ms 内到、translations 24k→16k→24k 往返相关 1.0000）、anthropic Python SDK（max_tokens / end_turn）、openai-node 7.71 的 OpenAIRealtimeTranslationWS（它只认 https，测试脚本本进程起 TLS 终结器）和浏览器写法的原生 WebSocket 打 echo 全过；**阿里云欠费账号真测一次 4xx 映射**：chat / chat 流式 / responses 回 403 + code Arrearage，anthropic 回 403 permission_error。dashscope 的结束原因与其余错误码只对照了官方 SDK 源码与测试样例（单测）。脚本 `gateway/compatgw/testdata/turns_sdk.py`、`translations_sdk_node.mjs`。
- **OpenAI / Gemini 的 turn_end 与上游错误分类**（分支 t3/openai-gemini-turn-end-errors；**仅对照文档 / SDK，未真测**），和 dashscope 一致：
  - `openai`（`drivers/openai/errors.go`）：Chat Completions 按 finish_reason（stop / length / content_filter；tool_calls 等按 stop 带原值），流式等 [DONE]；`/v1/realtime` 每个 response.done 发一次（completed → stop，cancelled turn_detected / client_cancelled → interrupted，incomplete max_output_tokens / content_filter → length / content_filter，failed → error 且会话继续）；`/v1/realtime/translations` 没有 response / 轮次、也没有「这段说完」的事件，不发正常结束的 turn_end。错误先按 error.code（[官方错误码页](https://developers.openai.com/api/docs/guides/error-codes.md)：credit_balance_exhausted、*_spend_limit_exceeded、insufficient_quota 等账单类虽是 429 但「重试没用」→ 403 类；slow_down → 429；server_is_overloaded → 502），再按 type，最后按 HTTP 状态（openai-python `_make_status_error`）；WebSocket 握手被拒也按状态码 + 错误体归类。Realtime / 翻译的 error 事件：握手阶段致命；之后按 SDK「Most errors are recoverable」不断会话，发 TurnEnd{error}（实时对话有 response 进行中时不发，等它的 response.done），服务端随后关连接才算致命，结束原因是那条 error。
  - `gemini`（`drivers/gemini/errors.go`）：turnComplete 时发（这一轮有输出 / 被打断 / 带原因才算一轮）：收到过 interrupted → interrupted；否则按 turnCompleteReason（google-genai types.py：NEED_MORE_INPUT → stop，各类 *PROHIBITED* / *SAFETY* / BLOCKLIST / RESPONSE_REJECTED → content_filter，MALFORMED_FUNCTION_CALL → error）。Live 协议没有 finishReason / 长度上限标志，不会报 length。错误按 Google API 错误体的 status（INVALID_ARGUMENT → 400、API_KEY_INVALID → 401、FAILED_PRECONDITION / PERMISSION_DENIED → 403、NOT_FOUND → 404、RESOURCE_EXHAUSTED → 429、INTERNAL / UNAVAILABLE / DEADLINE_EXCEEDED → 502），认不出按 HTTP 状态；会话中断开按关闭原因里的规范状态名，再按 RFC 6455 关闭码（1007 / 1009 → 400，1008 → 403，1013 → 429，1001 / 1011 / 1012 → 502；google-genai 测试里的 1007 样例与此一致）；会话中收到错误体消息也致命。
  - 验证：样例回放单测（openai-python 3.65 / google-genai 3.7 源码与测试、官方 API 参考与错误码页），出处写在每条旁边，构造的样例单独标注；`wsfake` 新增按指定关闭码断开。
- **WebRTC 音频**（已合并）：网关边界 Opus ⇄ PCM16（cgo 调系统 libopus，`media/opus`；`-tags noopus` / `CGO_ENABLED=0` 时退化成桩）+ 纯 Go 重采样（`media/resample`）；Pion 自带的 NACK / RTCP 报告 / TWCC；ICE 服务器可配置，默认为空、不内置第三方 TURN。真测：16k/24k/44.1k/48k 往返相关系数约 0.997；10% 丢包下开 NACK 帧完整率 100%（关掉约 91%）。发布包动态链接 libopus（`release.yml` 已改）。
- **协议版本号 + 开发者文档**（分支 t3/protocol-version-dev-docs）
  - 自家网关协议（httpgw / wsgw / rtcgw）版本 `0.1`、稳定级别 `experimental`（`gateway/protocol.go`）：每个响应（含 `/healthz`、WebSocket 握手、WebRTC answer）带 `X-Vox-Protocol` 头；`GET /v1/protocol` 回 `{version, stability, binary_frame}`（浏览器读不到握手响应头时用）；客户端可用 `X-Vox-Protocol` 头或 `?vox_protocol=` 声明版本，不兼容回 400，不声明不检查（老客户端照常）。兼容规则照 semver 的 0.x：主次版本都相同才兼容，1.0 起只看主版本；只加可选字段 / 新控制帧不改版本号。兼容接口不带这个头。voxprobe 每个请求都声明版本。CORS 放行 `X-Vox-Protocol` 请求头，暴露 `X-Vox-Protocol`、`X-Vox-Session`。
  - `docs/dev/`：快速开始（`go run ./cmd/vox` 即带 echo，无需密钥）、鉴权、兼容接口（逐端点的支持 / 不支持、错误映射、turn_end 映射、官方 SDK 例子）、字幕快照格式 v1、自家协议（试验）、driver 状态与写法。所有例子都打 echo 实跑过（openai-python 3.65、anthropic 2.17、Node 22 原生 WebSocket），示例 driver 也编进内核跑过。
  - 顺手修：README 的 curl 例子没带令牌（会 401）、还写着「尚无鉴权」，目录表缺 compatgw / openai / gemini / catalog / captionfeed。
- **多人互通 第 1 项「流与凭证」**（分支 t3/stream-credentials，已合并，2026-12-06）。
  - 新包 `stream`。流地址 `vox1:<所有者公钥>/<流 ID>`；机器身份：一个 32 字节主种子派生 Ed25519 签名密钥和 X-Wing 收密钥用的密钥，内核存文件（0600，别人可读就拒绝加载），App 以后存钥匙串。机器身份是从原「账号与机器身份」一项提前过来的，因为签凭证要用。
  - 凭证：自定格式的签名链（思路同 Biscuit）。根凭证由所有者签，持有者能往下分出权限更小的（权限、Kind、有效期只能收窄），可封口（只能用不能再分）、可绑定持有者机器（可改绑不能解绑）；每层有编号，撤销上层连带下层；撤销名单记到凭证过期为止。格式带版本号和算法字段，以后加 ML-DSA 不用推倒重来。
  - 帧加密：AES-256-GCM，按纪元换密钥；每个发布方实例一个随机盐，重启后序号重来也不会撞 nonce；流地址、纪元、Kind、Seq、TS 绑进认证，中继改明文字段、挪帧、重放或乱序都会被识破，跳号（丢帧）不报错。
  - 密钥分发两条路：分享链接直接带流密钥（`vk1.…`，拿到就能解）；或订阅方出示机器身份，所有者用 HPKE + X25519/ML-KEM-768 混合（X-Wing，后量子）信封把密钥包给它，外套所有者签名。信封作为控制帧在流里广播、服务端按收件方过滤，经中继时由中继把「谁连上来了」转交所有者，所有者自己重新验证凭证和身份证明，不信中继。撤销后换密钥，被撤销的机器拿不到新密钥。
  - 协议与传输：`Conn` 接口（有序、可靠、按消息分界），握手 challenge → hello（凭证 + 可选身份证明）→ welcome / 错误码。`Host` 托管流，凭证到期主动断开；`HostOptions.Relay` 开中继模式，所有者 `Publication.Forward` 把流转发进来，中继只凭地址里的所有者公钥验凭证，加密流里拒收明文和非所有者的密钥帧。传输三种：同进程 `Pipe`（走同一套握手，不另开捷径）、`stream/streamws`（WebSocket，直连或经中继）、`stream/streamrtc`（WebRTC DataChannel 点对点，HTTP 一次 POST 换 offer/answer）。`Uplink` 往别人托管的流里发帧。
  - 命令行 `cmd/voxstream`：`relay`、`publish`（从标准输入签凭证 / 撤销 / 换密钥）、`subscribe`、`id`。
  - 验证：单测（Go 1.27.4，`-race` 连跑 10 次）覆盖凭证、加密、各类拒绝、到期断开、撤销连带子凭证并换密钥、经中继订阅 / 撤销 / 关闭、中继冒充所有者被拒、WebSocket 中继、WebRTC 点对点（含 32 KB 大消息、拒绝原因穿过 DataChannel）。本机多进程联调（一个中继、一个所有者内核、多个订阅方进程）17 项全过：点对点 WebRTC、直连 WebSocket、经中继各收到解密帧；持有者不符、缺身份证明、越权 Kind、只有发布权去订阅、加密流无密钥都被拒；3 秒凭证经中继和点对点都按时断开、重连被拒；撤销后经中继和点对点的连接都被断开、重连被拒，换密钥后其他人照常收。
- **多人互通 第 2 项「跨机器调模型与选路」**（分支 claude/project-thread-45arhr，2026-12-06）。
  - 凭证（`stream`）加权限 RightCall（调这个节点的模型）、RightSignal（经这个节点牵线）和 profile 范围（往下分只能收窄）；节点地址 = 机器公钥 + 全零流 ID。
  - 节点间调用协议（新包 `node`）跑在 `stream.Conn` 上，没走原计划的 /v1/ws：调用方出示节点主人签的凭证并签挑战，节点也签这次握手证明自己是凭证里那台机器；WebRTC 上把双方 DTLS 指纹算进握手，牵线的人偷换 SDP 夹在中间时签名对不上。错误跨节点保留分类。
  - 牵线：常开节点只转交 offer / answer（`node.Rendezvous`），之后两台机器点对点；`streamrtc.Link` 一对机器一条长期连接，每次调用开一条新通道。网关新入口 `gateway/nodegw`：`/v1/node`、`/v1/node/signal`、挂到常开节点的重连循环、撤销名单文件（改了一秒内生效）。本机令牌照旧。
  - 新 driver `node`：把远端节点当上游（`url` 直连或 `rendezvous` 牵线），连不上就让内核换路。命令行 `vox -node / -signal / -register`、`vox id`、`vox token issue|revoke|show`。
  - 选路（`engine`）：路线 profile 列候选；安全等级 direct / own / other（第一跳是本机、在 `my_machines` 里、还是别人的机器，再和远端报的那段取较弱的），低于 `min_security` 的不用，这条在选法之前、换选法也改不了；默认按首字延迟（第一帧输入到第一帧输出，滑动平均）挑，没测过的先试一次，最近失败的冷却；`WithSelector` 可换。会话信息带 caller / via / node / security，路线没有可用候选回 503。
  - 验证：单测（含 `-race`）；本机多进程联调（常开节点、被调节点、调用方三个进程，各自独立身份）15 项全过：牵线后点对点经 B 调到模型、会话信息带 B 和 own、B 记下调用方、常开节点上没有会话；范围外 profile、持有者不符、过期、运行中撤销、别的节点签的凭证都被拒；路线先试没测过的候选、之后挑快的，B 重启成慢节点后走一次就换回直连，B 下线后退回直连。脚本留在频道文件 `vox-node-mp/run.sh`。
  - 同一分支顺带做了 dictate 讨论定下的两处内核缺口：
    - dashscope 语音识别：模型名带 `asr` / `paraformer` 的走识别，按名字分五种接口（兼容 chat 整段、原生同步整段、run-task 流式、Realtime 协议流式、上传 OSS 后异步转写），推断不出要求配 `asr_api`。整段接口 Unary，流式接口 Duplex（原文字幕快照）+ Unary。**仅对照官方 SDK / 文档，未真测**；和 dictate 清单有两处不同（qwen3-asr-flash-realtime 走 Realtime 协议不是 run-task；filetrans 要带 OssResourceResolve 头，qwen3 的 filetrans 用 `file_url`），按官方的写。
    - 兼容接口转写会话 `/v1/realtime?intent=transcription`：模型用 `?model=` 或 `transcription.model` 指定；VAD 模式用 Duplex、模型断出的每句变成 committed + 增量 + completed，手动模式每次 commit 一次 Unary；completed 带 usage（token 或时长）。echo 加 `asr` 模式扮识别模型；官方 openai Python SDK 两种模式、两种指定模型的方式和拒绝路径打 echo 全过（`gateway/compatgw/testdata/transcription_sdk.py`）。
- **多人互通 第 3 项「App 补齐」**（分支 claude/project-thread-ip8uu2，2026-12-06；用户说先不看界面，直接合）。
  - 内核：`contract.LiveTranslate`（模型声明能做实时翻译、源 / 目标语种、能否自动识别源语种）和 `contract.Presetter`（driver 报厂商名、密钥环境变量、凭一把密钥就能用的预设）。dashscope、openai、gemini 三家的实时翻译模型都声明了；dashscope 的 `endpoint` 可写 `auto`：先试北京站，密钥被拒再试国际站，记住试通的那边。
  - App：密钥按厂商各存一把（钥匙串 `<厂商>-api-key`，阿里云沿用旧条目）；「模型」页填 / 换 / 删密钥、列出内核报的模型和语种能力；翻译面板加模型选择（默认自动），语种列可用模型的并集，做不到的置灰写原因。流水线按能力挑模型（`pipeline.Pick`），App 不再认识具体厂商。
  - 谁在调模型：从会话信息（`SessionInfo.Node / Security`）读，面板显示「本机 · 直连 阿里云百炼」，经别人的节点时醒目提示。
  - App 开内核接口：127.0.0.1:8080，和 `cmd/vox` 同一套入口、同一个本机令牌，默认打开、只听本机；「接口」页有开关、地址、复制令牌（Go 直接写剪贴板）、本机身份、允许连接的机器名单（存 `$XDG_CONFIG_HOME/vox/app-api.json`，0600）。
  - 验证：内核 `go vet / go test / CGO_ENABLED=0 go build` 全过；App `wails3 generate bindings`、前端 build、`go vet / go test / go build -tags gtk3,production` 全过；新增单测覆盖地域回退、模型列举与挑选、置灰原因、路线文字、名单存取。**没在真桌面上看过界面，没用真密钥跑过。**

- **App 开节点入口**（分支 claude/project-thread-ttctqy，2026-12-06）：朋友的机器能凭凭证连进你的 App，借你的模型。
  - App（新包 `app/nodeentry`，不依赖 Wails）：节点入口单独开一个端口（默认 8787，所有地址，只挂 `/v1/node`），默认关；本机令牌接口照旧只听 127.0.0.1，令牌不上网络。放行要两样都对：凭证（本机签、没过期、没撤销、绑定在对方机器上）和名单（对方的机器身份此刻在名单里）。加进名单时签一张绑定那台机器的调用凭证（90 天，存在 `app-api.json` 里，「复制凭证」写剪贴板）；移出名单 = 撤销凭证 + 立即断开它的会话；可「重新签发」（旧的作废）；关掉入口时进行中的会话一并断开。和 `vox` 命令行共用机器身份和撤销名单，`vox token revoke` 也会断开 App 上进行中的会话。「接口」页列出本机网卡地址、每台机器的凭证到期日和正在进行的会话数；面板上调模型的机器显示名单里的名字。App 一把密钥都没填时，别的机器连进来得到「没有可用路线」。
  - 内核：`nodegw.Server` 可按函数现取租户（App 换密钥会重建租户）；跟踪进行中的调用，`Recheck()` 按撤销名单和 Admit 重查，不再允许的立即断开并在 done 里带上原因（撤销 / 被拒）；`vox -node` 每秒重查一次，撤销对进行中的会话也生效（以前只拦新连接）。修了会话被断开时 WebSocket 先被关掉、done 发不出去的问题。新包 `gateway/entry`：本机接口的入口组装，`cmd/vox` 和 App 共用（以前各写一份）。
  - 验证：内核和 App 的 `go vet / go test`（新增单测含 `-race`）、`CGO_ENABLED=0 go build`、App 前端 build 和 `go build -tags gtk3,production` 全过。本机多进程联调 20 项全过（脚本在频道文件 `vox-node-mp/app-entry/`）：A 跑 App 的节点入口（租户只有 echo），B、C 是独立身份的 `vox` 进程，官方 openai Python SDK 3.65 打 B / C 的兼容接口、经节点协议到 A：名单里的 B 非流式、流式都通；C 偷用 B 的凭证、C 有 A 签的凭证但不在名单、别的节点签的凭证、过期凭证都被拒；B 的 Realtime 长会话在移出名单、关掉入口、`vox token revoke` 后都立即断开；移出后旧凭证一直作废，换新凭证、重新签发后能用。另验证 `vox -node` 上 `vox token revoke` 一秒内断开进行中的会话，原有 15 项跨机器调用联调照样全过。**没在真桌面上看过界面，没跨机器、没用真密钥。**

- **收尾小事**（分支 claude/project-thread-g67e6n，2026-12-06）
  - `TestTranscriptionVAD` 偶发失败查清：网关没错，是测试按整条事件序列查顺序，而 session.update / commit 的 error 和识别结果走两条互不等待的路，机器忙时 error 会插到前面。4 核上 24 个进程并行压测复现（改前 7 个进程失败），改成只查识别事件的顺序后 1440 次全过。
  - 压测时顺带发现 `TestRealtimeCaptions` 也偶发，背后是真问题：Realtime 兼容接口 cancel 后马上 `response.create`，模型还没处理打断的话，被取消那一轮的残余（和它的 turn_end）会落进新 response 并把它收成 cancelled。改成发过 turn_end 的 driver 保持静音到被取消那一轮的 turn_end；不发 turn_end 的 driver 丢掉已经排在队列里的残余。新增稳定复现的单测（改前必失败）。整个 compatgw 包并行压测 160 次全过。
  - Anthropic 格式的 `/v1/models`：同一路径按 `anthropic-version` 头分格式，字段对照 anthropic-python 2.17 的 `ModelInfo`，支持分页（after_id / before_id / limit）和 lifecycle 过滤；另加 `/v1/models/{id}`（两种格式都有）。官方 anthropic Python SDK 2.17 打 echo 真测：list、自动翻页、before_id、lifecycle、retrieve、beta.models、未知模型 / 坏游标 / 坏 limit / 工作区头 / 坏令牌都按预期；官方 openai SDK 打同一路径仍是 OpenAI 格式（脚本 `gateway/compatgw/testdata/models_sdk.py`）。`count_tokens` 没做（没有可靠的分词办法）。

- **App 借别的电脑的模型**（分支 claude/project-thread-sztbsh，2026-12-06）：App 能把别的电脑当模型上游，面板上的调用方显示名字。
  - 内核：节点协议加 `list`，拿着对方签的凭证问「我能借哪些模型」（按凭证范围过滤，不列会转回调用方自己的模型）。`drivers/node` 加 `Merge`：借来的模型变成隐藏的候选 profile（`名字@机器 ID 前 12 位`），和本机同名模型并成一条路线（本机的改名 `名字@local`），插件看到的模型名不变，用哪条由选路决定；只有别的电脑有的模型就是只含远端候选的路线。`engine.Profile` 加 `Hidden`（不列出、只当候选，按名字仍能调）；替别的机器调时只用本机自己的模型（`OpenOptions.Lent`，节点入口填），不再转给它借来的机器，对外也只列这些（`Tenant.Lendable`）：路由只由发起的那台选，几台互相借都不会绕圈，发起方看到的安全等级也如实。节点 driver 可带上次问到的 spec，对方不在线时照样列出、照样能报能力。
  - App（新包 `app/borrow`，不依赖 Wails）：「模型」页加「借别的电脑的模型」：填名字、地址（`IP:端口` 就行，默认 8787）、对方「复制凭证」给的凭证、是不是自己的电脑（安全等级 own / other）；添加时连一次问清对方的模型，出错说人话（凭证不是签给本机的、本机自己签的、不在对方名单里、过期 / 撤销、连不上）。列表显示每台的模型、凭证到期日、正在用的会话数，可刷新、移除、改「自己的电脑」。存 `$XDG_CONFIG_HOME/vox/app-borrow.json`（0600）。改动会重建租户，有会话在跑时拒绝（同换密钥）。面板的调用方先按借来的电脑名字、再按放行名单的名字显示，都没有才显示 ID 前 8 位。
  - 验证：内核和 App 的 `go vet / go test`、`CGO_ENABLED=0 go build`、App 前端 build 和 `go build -tags gtk3,production` 全过；新增单测覆盖 list、合并路线、离线回退、缓存 spec、添加时的各种错、替人调不再转。本机两个进程互相借（经本机网卡地址，进程是 App 去掉界面和音频的模型部分，脚本在频道文件 `vox-borrow-mp/`），官方 openai Python SDK：A 的模型列表每个名字一次、没有内部候选名；只有 B 有的模型经 B 调，B 记的调用方是 A；流式、Realtime 经 B；同名模型先本机、再试一次 B，之后稳定走更快的那边；双方互相借时都不转回去；B 移出名单后只在 B 有的模型如实报错、同名模型退回本机；A 重启、B 离线时模型照样列出、同名模型走本机；离线刷新报连不上且不丢上次的模型；B 回来后刷新能用；移除后列表回到本机。另加第三台 C 绕成 A 借 B、B 借 C、C 借 A：B 借给 A 的只有 B 自己的模型，A 拿不到 C 的；A 经 B 调时 C 一次都没收到，B 经 C 调时 C 也不转给 A；合计 40 项全过。**没在真桌面上看过界面，没跨机器，没用真模型。**

- **撤回「拉」的那一版 A 到 B**（2026-12-06 深夜）：回退三个提交 bd31458（送和选）、20638fe（HTTP 入口）、de0c604（App 送给听的人）。去掉的有：选路里「带送字只挑中继、排除本机、没中继就报错」，字幕流代送（`/v1/node/stream`、听的人往返记录），`vox listen -invite` 和 `node.Listen`，邀请码 `vi1.`，`/v1/captions`，`engine.ListenRelays`，App 的「听的人」设置页。保留「测」的通用积木（`ping`、`timing` 的 `first_text_us`、`list` / `describe` 报出字时间、`engine.Legs`、`Tenant.Probe`）。bd31458 里顺带的「复用的旧点对点链路握手失败时丢掉重连再试一次」是通用修复，单独补回。验证：内核 `go vet / go test / CGO_ENABLED=0 go build` 全过。
- **A 说的话推给 B（第二版，按已拍板「A 说的话到 B 看到的字」做的）**（2026-12-06 深夜）：
  - 内核：凭证加 `deliver` 权限（隐含 `probe`），B 签给 A；节点协议加 `deliver` 操作（只收文本和控制帧），`Request.Deliver` 带委托、`Request.Via` 带来源证明，`Welcome.Down` 报被调那台到每个收字方的往返。A 托付中继时把 B 的凭证往下分成「只能送字、绑定 R、12 小时」的一张，加 A 签的来源证明（凭证文本谁拿到都能往下分，所以要证明是 A 托付的），B 按凭证根层绑定的那台（A）查名单。`engine.OpenOptions.Deliver` 列收字方：X = A 时会话自己订阅文本推给 B（推字失败不拖垮会话，记在 `Session.Deliveries`）；X = 别的机器时开会话把委托交给它，由它推（`nodegw` 里本机就是 B 时字不走网直接进 Inbox，否则直连 B）。选法：有收字方时按整段 T(X) = A 到 X + X 出第一个字 + max(X 到各收字方) 排序，数据不全的按配置顺序排在后面，最近失败的最后；量往返在后台跑，每条路线一分钟最多一次。
  - 命令行：`vox say -deliver to.json`（A 说一句，打印路线和送到哪些机器）、`vox -node -inbox`（B 把收到的字打到标准输出）。
  - App：「接口」页名单每台机器加「可以给我送字」开关（凭证一律签成调用 + 送字，开关只在名单上，关掉立即断开）；「模型」页借来的机器存「把我说的话送过去」，「让别人听懂我」面板「送到」里每台能收字的机器一行开关，开始说话时交给内核（由谁调内核定，面板路线后面显示「也送到 …」）；B 收到的字进「听懂别人」和悬浮字幕，标出说话人。借来的机器没有模型、但凭证带送字权限时也能加。
  - 验证：内核 `go vet / go test / CGO_ENABLED=0 go build` 全过；新单测覆盖三种走法（A 本机推 / 中继推 / B 本机调）都送到且 B 看到「A 的字，经谁送来」、B 移出名单后三种都被拒、委托不能放宽 / 不能被别的机器冒用 / 不带来源证明被拒、按整段选（中继到 B 慢时改由 B 调）。App `go vet / go test / go build -tags gtk3,production`、前端 `tsc + vite build` 全过；App 单测覆盖名单开关放行（自己推 / 中继推、中继不用在名单里、关掉立即断开、旧凭证看得出要重签），两个 App（真 TCP）A 借 B、勾送字后说话字进 B 的收件、B 关开关后被拒。本机三个 `vox` 进程（A、R、B，echo）跑通三种走法。**只用 echo，没跨机器，App 界面没在真桌面上看过。**
- **中继经牵线连上 B**（2026-12-06 深夜）：B 在路由器后面、只挂在常开节点上时，中继 R 也能把字推给 B，三种走法（A 本机推 / R 推 / 交给 B 调）都不再要 B 的直连地址。
  - 委托（`contract.Delegation`）加 `rendezvous` 和 `signal_token`：A 的收字方配置是牵线的，交给 R 的委托里带上牵线入口，再把 A 自己的牵线凭证往下分成「只能牵线、只能连 B、绑定 R、和委托一样 12 小时」的一张（`node.DelegateSignal`）。交给 B 自己调时不带（字不走网）。
  - 牵线凭证带范围时，范围是能连的节点：只能 connect 到范围里的机器，不能 register（`node.Accept`）。R 拿到的那张连不了常开节点上的别的节点，也不能把自己挂上去；老版本常开节点不认范围，最多就是没有这层收窄。
  - R 这边（`nodegw`）：有直连地址先直连，否则经委托里的常开节点牵线、WebRTC 点对点连 B，节点握手照样绑双方 DTLS 指纹，凭证链和 B 的名单校验不变。到 B 的链路按「B 的机器 ID + 牵线入口」各留一条（别人在委托里填假的牵线入口，建出来的链路只给同一个入口用），之后每次推字、量往返只在上面开一条通道；没有通道且 5 分钟没用就关（`Server.PeerIdle`）。`vox -node` 的 `-ice-server` 也用在这里。量「R 到 B」那一段（选路用）走同一条链路。
  - 「经牵线建链路、复用、旧链路握手不通就重新牵线」从 node driver 里抽成 `node.Peer`，driver 和中继共用。`vox token issue -scope` 对 signal 凭证表示能连的节点。
  - 验证：`go vet / go test / CGO_ENABLED=0 go build` 全过，改到的包 `-race` 连跑 3 次；新单测覆盖 B 只能牵线连到时三种走法都送到且 B 看到「A 的字、经谁送来」、常开节点不再接新牵线时 R 照样用旧链路推到、R 量得到它到 B 的往返、给 R 的牵线凭证连不了别的节点 / 不能挂上来 / 别的机器用不了 / 不晚于 A 的原凭证、A 的牵线凭证没牵线权限时委托生成失败、链路复用与闲置关闭。本机多进程联调 18 项全过（脚本在频道文件 `vox-rv-deliver-mp/run.sh`）：常开节点 S、B（`-node -inbox -register`，直连地址不给任何人）、中继 R、A（`vox say`），三种走法各一句都送到 B；R 和 S 分开、合成一个进程（`-node -signal`）各跑一轮。**只用 echo，没跨机器、没过真 NAT**；桌面 App 还不能挂到常开节点（见已知问题），所以这条路目前只有命令行用得上。
- **中继推字的委托续期，节点入口限连接数和限频**（2026-12-07）：
  - 续期：A 交给中继（或交给 B 自己调）的委托只有 12 小时，到期 B 就断开推字连接。现在会话还在时，A 在委托剩一半有效期时重新往下分一张（`PrepareOptions.Renew`，收字方的牵线凭证一起换），经节点协议新加的 `redeliver` 消息交给 X（`Welcome.Renews` 表示对方接受，老版本不发）。X 是中继：先用新委托连好 B，再关旧连接（等 B 收完旧连接上的字）再接着推，字不丢、顺序不乱；连不上 B 时退避重试，旧连接照用到它自己到期。X 是 B 自己：验过新委托后把到期时间往后挪。B 本机收字每推一帧都重查到期和名单，中途把 A 移出名单立刻停（原来要等会话结束）。往下分的委托不会比 B 签给 A 的原凭证长，原凭证到期就续不了。
  - 限频：`nodegw.Limiter`（`cmd/vox -node` 和 App 节点入口默认开 `DefaultLimits`）：每台调用方同时在跑的调用 64 个、同时在推的收字方 32 个（不算本机自己）、全机推字连接 256 个，按调用方的令牌桶限新开推字的速度（每 2 秒 1 个、突发 32）；超了回「对方太忙」（`node.ErrBusy`），调用方按普通失败选下一条路。不放在 Admit 钩子里：Admit 每秒会被重调一次（名单变了立即断开），不能拿来计数。
  - 验证：`go vet / go test / CGO_ENABLED=0 go build` 全过，改到的包 `-race` 连跑。新单测（真 ws / 点对点连接，委托缩到 2 秒、B 的时钟偏差缩到 50 毫秒）：中继推 4.5 秒的会话 B 一个字不丢、换过连接、每一路正常结束（直连和经牵线各一个）；原凭证很短时 B 按到期断开中继、A 的会话照常；交给 B 自己调时续期生效、中途关名单在下一句停；限频各项（同时推的收字方、速度、ping 带收字方也算）回「对方太忙」，额度放回后能再开。**只用 echo，没跨机器；没用 12 小时的真实委托跑过长会话。**
- **送字结果回报给 A、说话中途改「送到」**（2026-12-07）：
  - 回报：每个收字方一份送字情况（连接中 / 在送 / 送完 / 没送到 + 原因），作为控制帧 `deliver`（`contract.CtlDeliver`）进会话输出，不推给收字方、不算首帧延迟。X = A 时 A 的会话自己发；X 是别的机器（中继 R 或 B 自己）时那台的会话照样发，经节点调用原样转回 A，会话结束后推字收尾的最后情况随 `done` 带回（`deliver` 字段，最多等推字收尾 3 秒）。`Session.Deliveries` 改成按收字方记情况。推字连接（`node.NewPusher`）后台一直读对方：B 中途把 A 移出名单、关掉「可以给我送字」时，即使正好没字可推也立刻报没送到；B 自己调时这一路不走网，`nodegw.Recheck` 一并检查。
  - 中途改：`Session.SetDeliver` 整组替换收字方，由谁调不变。X = A 时新加的立刻订阅推字、去掉的正常收尾；X 是别的机器时把整组新委托（绑定那台）用节点协议新消息 `deliver`（13）发过去，那台的会话照样整组替换，验不过的那一个报没送到、不断开调用；中途加的要中继替它去连时照样过 `nodegw.Limiter`。被调的那台在 welcome 里报 `updates` 才发；老版本不报时 `SetDeliver` 返回不支持，新加的报「下次开始说话时生效」。和委托续期合在一起：续期按那台手上现在的那组重新分（开始时没带、中途加的也续），节点入口按当前这组验 `redeliver`（续期的 `redeliver` 占了 12）。
  - App：「让别人听懂我」的「送到」里每台机器一行显示送到没有（没送到标红带原因），说话中途勾选 / 取消立即生效；路线后面的「也送到 …」去掉了。`vox say -deliver` 三种走法都打印每台的结果。
  - 验证：内核 `go vet / go test -race / CGO_ENABLED=0 go build` 全过；新单测覆盖本机调时的情况序列、收字方中途断开立刻报、本机调 / 别的机器调时中途增删；跨进程（真 WebSocket、三个节点入口）单测覆盖三种走法（A 推 / 中继推 / B 自己调）都把 B 的结果报回 A、B 移出名单时中继推的原因回到 A、说话中途加上 / 去掉 B 立即生效且 B 只收到中间那句、B 中途关掉送字三种走法都立刻报回、中途加的验不过只报那一个。App `go vet / go test / go build -tags gtk3,production`、前端 `tsc + vite build` 全过。**只用 echo，没跨机器，App 面板没在真桌面上看过。**
- **B 直接看 A 的字 第 1 块「测」**（分支 claude/project-thread-7sthvx，2026-12-06）：内核能把一条线路拆成三段各自量，给后面的「选」用。（其中「A 把只能量的凭证往下分给听的人、听的人自己量中继」属于已撤回的「拉」；第二版里 R 到 B 由 R 自己量，`RightProbe` 留着没删。）
  - 三段：A → 调模型的那台（A ping 它，往返折半）；那台出第一个字（那台自己量「收到第一帧输入 → 第一个文本帧」，不含网络）；那台 → 每个听的人（听的人自己 ping 它，往返折半）。分开量、不拿整体延迟去减：听的人那段 A 感受不到，字不经过 A。单程按往返折半算（两个方向一般对称，不对称的部分不对时就量不出来）。
  - 节点协议（仍是 v1，新增的都向后兼容）：`ping` 操作（welcome 后 ping / pong 原样回，最多 64 次）；调用方在 hello 里带 `timing`，被调的那台出第一个字时回一条 `timing`（`first_text_us`），老版本两边都忽略；`list` / `describe` 里报那台自己调这个 profile 的出字时间（`latency`），没调过就不报，别的机器不用先调一次就知道。
  - 凭证加 `RightProbe`（只能量延迟）：能调、能牵线的凭证隐含它，所以 A 能把自己调中继的凭证往下分一张「只能量、绑定听的人那台」给听的人，听的人量得到却调不了模型。没新加信任关系，沿用「凭证可往下分、可绑定持有者」。
  - 内核（`engine`）：选路统计每个候选多记两项：`model`（调模型那台出第一个字，本机调的是本机量的，经别的机器的用那台报的）和 `rtt`（本机到第一跳的往返，ping 的中位数）；`Tenant.Probe` 并发量路线里经别的机器的候选；`LegsOf` / `Legs.Total` 把三段拼成「开口到最慢的听的人看到第一个字」，缺数据时不拼（缺的段不能当 0）。选法本身没改，还是按整体首字延迟（改成按整段选是第 3 块）。
  - 接口：自家 HTTP 加 `POST /v1/profiles/{name}/probe`；命令行加 `vox ping -token … <url>`、`vox token delegate`（往下分凭证）、`vox token issue -rights probe`。
  - 验证：`go vet`、`go test`（改到的包加 `-race`）、`CGO_ENABLED=0 go build` 全过；新增单测覆盖权限隐含与收窄、直连和牵线点对点两条路的 ping、远端回报出字时间、分出去的「只能量」凭证调不了模型 / 别的机器用不了、list 报出字时间。本机多进程联调 12 项全过（脚本在频道文件 `vox-legs-mp/`）：R 的 echo 每次停 120 ms 当模型，A↔R、R↔B 之间用代理各加 25 / 40 ms 单程，量出来 A→R 25.7 + R 出字 120.6 + R→B 40.9 ms（设的 25 + 120 + 40）。**只用 echo，没跨机器，没量过真模型。**

---

## 下一期主阶段：多人互通（已定，2026-12-06；同日按边界重排）

场景分析见 `docs/SCENARIOS.md`：模型出首字约 1.8 s，路线差别几十到两百毫秒，是网络能省的全部（延迟优先，照样要抠）。大家在 Discord、VRChat 等第三方应用里交流，两个 Vox 之间传字幕不是这一期的主场景；这一期跨机器做的是换条更快或有模型的上游，「A 的字到 B」见已拍板「A 说的话到 B 看到的字」。

工作项：

1. **流与凭证（内核，新包）**（已完成，2026-12-06，见「已完成」）。其中机器身份和凭证会被第 2 项复用；流的跨机器分发（Vox 之间传字幕、网页观看）先放着，等真有场景再接。
2. **跨机器调模型与选路（内核）**（已完成，2026-12-06，见「已完成」；顺带做了 dictate 要的阿里云识别模型和兼容转写入口）：合并原「中继服务」「中继代调模型」「选路」。
   - 新 driver：把另一台 Vox 内核当上游，帧原样往返（实际走 `stream.Conn` 上的节点协议，没用 /v1/ws、/v1/rtc，见「已完成」）。
   - 网关认机器身份 + 凭证（复用 `stream` 的身份和凭证链），不再只有一个本机令牌；能区分是谁、给多少权限，留限频 / 连接数 / 存活时间的钩子。
   - 节点互连：常开节点帮两个节点交换连接信息（信令），之后点对点直连（内核已有 WebRTC）；只连主人允许的节点。常开节点也能用它自己的密钥或免费模型替别人调；额度只留计费钩子，不做运营。
   - 选路：按实测延迟在可用上游里选，带安全等级，用户可设最低等级；选法可替换，不写死。
   - 不做：TURN、多地节点、账号、拿用户自己的密钥代调。
   - 验收：本机多进程联调：A 经常开节点交换信息后点对点连到 B，经 B 调到模型；未经允许 / 凭证不对 / 过期 / 撤销被拒；B 变慢时自动换回直连。
3. **App 补齐**（已完成，2026-12-06，见「已完成」；界面还没在真桌面上看过）
   - 流水线不再写死阿里云的两个实时翻译模型，改成向内核要「实时翻译」能力；可选厂商来自内核（阿里云 / OpenAI / Gemini 自己的密钥，或经别的机器），能力不同的按能力置灰并说明。
   - 显示这次是哪台机器调的模型、安全等级多少。
   - App 作为节点开接口：默认只听本机，插件和 OBS 字幕页从这里连；设置里可以允许指定的机器连进来（名单 + 机器凭证，2026-12-06 补上，见「已完成」的「App 开节点入口」）。
   - 阿里云地域按密钥自动识别（两个地域都试，哪边通用哪边），不做开关。
   - 不做：分享 / 订阅流、房间、登录界面。

不在这一期：账号与登录、官方服务（托管密钥、免费额度、多地部署）、网页客户端、TURN、Vox 之间传字幕的界面、Windows、Discord 语音、安装包、界面多语言。


## 进行中

（暂无）

---

## 待做（按优先级）

### P0 —— 让已有的东西能交到别人手里
1. **发 v0.4.0**：CI 和发版流程都已建好并试跑通过（推 `v*` 标签 → 构建 Linux 包 → 草稿 Release）。何时打标签由用户定；建议阿里云续费、补完成功路径真测后再发。
3. **KDE 悬浮窗真实画面确认**：沙盒 KWin 不给截图，只能由用户在自己桌面上开一次 App 看一眼（我们不在真实桌面上测试）。

### P1 —— 杠杆最大：让现有生态直接接入内核
4. **对外兼容接口（续）**：Chat Completions、Responses、Anthropic Messages、OpenAI Realtime、OpenAI Realtime Translation（`/v1/realtime/translations`）已完成，结束原因和上游错误码如实透传（见「已完成」）。待续费后真测：Responses / Messages 成功路径、livetranslate 经 `/v1/realtime` 与 `/v1/realtime/translations` 出真实译文（欠费账号的实时翻译握手和收尾都正常，只验证了生命周期）。
5. ~~本机最小鉴权~~（已完成，见「已完成」）。
6. ~~模型目录接入~~：`/v1/models` 和计费钩子都已接（见「已完成」）。
7. **VRChat OSC**：已完成（见「已完成」），待用户在真 VRChat 里看一次。**OBS 字幕页**暂缓：用户目前没有这个使用场景。

8. **字幕显示体验**（用户确认必须做：不管接什么插件，最后都是给人看的）。优先于渲染器选型。在单独的对话里推进（分支 `feat/caption-ux-round2`）。
   - **方向（用户 2026-12-06 定）**：不靠多轮打分挑出唯一方案。不同显示方式适合不同场景，按使用场景选。显示行为做成底层可配置能力 + 一组常用预设（第一轮 9 个变体是预设候选），用户在预设上微调；悬浮窗、OBS 页、观看平台共用同一个显示引擎。
   - **已完成（2026-12-06 合并）**：`captionstyle` v2 = 外观 + 显示行为（zones：放哪几路、原文 / 译文 / 两者、摆法、句块 / 翻页 / 上滚 / 跑马灯、位置、按路标签 / 染色 / 气泡；motion：吐字节奏、入场、改口、上移、退场），v1 配置读入时保留外观。9 个预设（第一轮变体，默认跑马灯 ticker，用户打分最高），换预设只换行为不换外观。显示引擎在 `app/frontend/src/caption`（画面 = f(快照, 时间)，实时和回放一致，不依赖 Wails，OBS 页以后可直接复用），悬浮窗已改用。设置页：预设卡片 + 实时预览 + 微调。规格见 `docs/caption-display.md`。验证：无头 Chrome 跑观看平台 9 预设 × 两份录制、设置页切预设 / 微调 / 还原。
   - 已有：录制格式 `app/captionfeed`（jsonl v1）、观看平台（`cd app && ./view.sh`）、样例 game-night（qwen3.8，只追加不改字）和真实改口录制 revise-night（本机离线 SenseVoice 识别 + argos 逐次重译 game-night 原音频）。
   - **真悬浮窗跑过一遍（2026-12-06）**：无头 sway（1920×1080，没有显卡）里开真 App 和 layer-shell 悬浮窗，新开发参数 `-replay` 把 game-night 按原时间回放进流水线出口，9 个预设逐个截图、记 CPU 和帧率（新开发参数 `-overlay-stats`）。画面和无头 Chrome 里一致，9 个预设都正常。性能：显示引擎（算画面 + React 提交）每帧 0.2–1ms，不是瓶颈；CPU 花在 WebKit 画和合成上。纯 CPU 绘制（不经 GL）时 9 个预设都稳 60 帧、没有慢帧，字幕在动时悬浮窗页面进程 22–54%、App 进程（往屏幕送整屏画面）约 30%，没字时接近 0；悬浮窗页面进程内存约 100 MB。修了两处：① 动画循环最多 60 帧（关掉合成时 WebKit 不跟显示器同步，实测跑到 113 帧白烧 CPU）；② 没有显卡（没有 `/dev/dri/renderD*`）时悬浮窗关掉硬件加速——否则 WebKit 用 Mesa 软件模拟 GL 合成，跑马灯吃约 1.6 个核、只有 45 帧且卡顿，perf 看约 3/4 时间在 llvmpipe 线程里；`VOX_OVERLAY_GPU=always|never` 可强制。复现脚本 `app/tools/overlaybench/run.sh`。
   - **渲染器结论：桌面悬浮窗继续用 webview，不换原生渲染器。** 理由：没有显卡的最差情况下也稳 60 帧；引擎本身很省；换原生要把显示引擎重写一遍，而观看平台、设置页预览、以后的 OBS 页都靠这一个引擎保证「看到的就是实际的样子」。游戏内、VR 也不写原生渲染器，见「字幕渲染方向」。真正值得省的是两样，留着不做：悬浮窗是铺满屏幕的透明表面，每帧送整屏画面（App 进程那约 30%）；多一个约 100 MB 的页面进程。
   - 待用户在自己桌面上看一眼（有显卡的真机没测）：`vox-app -overlay -overlay-stats -replay app/recordings/samples/game-night.jsonl`，看日志里的帧率。

### P2 —— 摆脱单一厂商、扩到主流平台
8. **更多模型厂商**：阿里云有 60 秒断连、免费额度用完等问题，需要替代。OpenAI、Gemini 两个 driver 已写好（见「已完成」），**仅对照文档 / SDK，未真测**。还差：
   - 拿到密钥后各真跑一次（实时翻译 + 实时对话），核对 `drivers/openai/{translation,realtime,errors}.go`、`drivers/gemini/{live,errors}.go` 文件头列的「没把握」各项，重点是 Gemini `usageMetadata` 逐轮还是累计、转写片段是增量还是快照、Live 实际用哪些关闭码；OpenAI error 事件之后服务端会不会关连接（决定可恢复 / 致命）。
   - 两家的实时翻译都只给追加的文本片段、不给句子边界，driver 按句末标点 + 1.5 秒静默分句（`drivers/internal/caption`）；效果要在观看平台上看一次。
   - OpenAI 实时翻译上游不报用量（目录按输入音频秒数计价），计费钩子会得到 `ErrNoUsage`；开了原文转写的实时对话，转写模型那份用量也没计。
   - 协议跟进：重录 `drivers/testdata/sdk_capture.py`（openai-python / google-genai 升级后），`go test` 会指出我们和新 SDK 的差异。
9. **全局热键**（分支 `t3/global-shortcuts-portal`，已合并进 main，merge commit 95ec049）：走 xdg-desktop-portal 的 GlobalShortcuts（纯 Go D-Bus，`app/shortcuts`），设置页新增「热键」页。
   - 动作：开始 / 停止「听进来」、开始 / 停止「说出去」（虚拟麦克风输出）、显示 / 隐藏悬浮字幕。按下时主窗口调和按钮同一套处理函数。不预设按键，第一次启用时桌面弹框让用户选；之后每次启动静默重新绑定（桌面记得按键，不再弹框）。portal 版本 ≥ 2 时设置页可点「更改按键」（ConfigureShortcuts），否则提示去系统设置改。
   - 降级：没有 session bus、没有 portal、portal 不带 GlobalShortcuts、非 Linux 时，设置页显示「当前桌面不支持全局热键」，启动不受影响。
   - portal 只认有同名 `.desktop` 文件的 app id，发行 tar 包没有：用户点「启用」时若系统里没有，就写一个 `~/.local/share/applications/io.github.w23x0.vox.desktop`（带 `X-Vox-Generated` 标记，只改自己写的），启动器里会因此出现 Vox。
   - 验证：协议层用私有 dbus-daemon + 假 portal（`go test`）；真 KDE 在 bwrap 隔离的无头 KWin + xdg-desktop-portal-kde 里跑（`app/shortcuts/sandbox_kde.sh`）：app id 注册、建会话、绑定、记住按键后再绑不弹框、ListShortcuts、ConfigureShortcuts 调用、ShortcutsChanged、模拟触发收到 Activated。绕过了两步：选键对话框无人能点，改用 kglobalaccel 的 `setForeignShortcut` 直接写入按键；按键用 kglobalaccel 的 `invokeShortcut` 模拟（只发按下，Deactivated 没测到）。
   - 待做：GNOME portal 没测（用户决定不测）；整个 App 没在沙盒里跑过热键链路（Go 事件 → 前端 → 开始/停止），只测了各段；用户在真 KDE 上点一次「启用」看对话框；按住说话暂不做（流水线没有「保持连接但静音」的能力，靠开始 / 停止会丢掉连接期间的话）；对话框没传父窗口和激活令牌，Wayland 上可能弹在后面；发行包应自带 `.desktop` 和图标。
10. ~~MCP 控制~~：不做（2026-12-06 定），见「已拍板的决定」。
11. **Windows 平台**：音频采集、虚拟麦克风、悬浮窗都要另做一套。Discord 语音依赖它。
    - **暂缓（用户 2026-12-06 定）**：手上没有 Windows，本地虚拟机太重不用。等有 Windows 机器接进 T3 Code（Linked environments）后，通过它做验证再开工。

### P3 —— 跨机器与中继
12. ~~WebRTC 完整化~~（已完成；TURN 兜底归到第 13 项的官方中继）。
13. ~~机器身份与配对、账号体系、官方中继~~：机器身份已在「流与凭证」完成；账号和官方中继属于官方服务，暂不做。
14. **Discord 语音**：复刻 `CalvBot/vencord-voicestreams` 思路（读 Discord 剪辑录制的共享内存，拿到每人独立 PCM + userId），在它的仓库里对接我们的接口。App 支持下载、装载插件。仅 Windows；用未公开接口、违反 ToS，因此只做外部插件，不进官方发行包。
15. ~~原生字幕渲染器、SteamVR 悬浮层、Linux Vulkan 层、Windows 注入式游戏内悬浮层~~：不做（2026-12-06 定），见「已拍板的决定」的「字幕渲染方向」。

### P4 —— 以后再说
18. **浏览器客户端连中继**：暂缓，不在多人互通这一期（2026-12-06 定）。
19. **移动端**：gomobile 编进安卓；iOS 等有开发者账号再说。

### 字幕显示层待补（已冻结：用户确认当前够用，不主动做，真遇到需求再捡）
- 左右边距分开设
- 指定显示器
- 样式版本迁移逻辑（version 2 出现前做即可）
- 「说出去」条目的外观（现在只有一个「我：」标签）

（OBS 浏览器源和字幕快照格式已提到 P1 第 7 项。）

### 持续性工作
- 跟踪 dashscope Python SDK 的提交，协议变化及时同步到 driver。

---

## 插件需求

外部程序（插件）提出、但 Vox 还没做的需求，先记在这里。Vox 是通用工具，不为单个插件的单个情况做功能：同一类需求有两个及以上插件提出时，才把它设计成通用能力、排进计划。这里只记需求，不写设计。

| 插件 | 想要什么 | 为什么 | 提出 |
|---|---|---|---|
| dictate | 在 App 里看插件自己的内容（比如它的听写历史） | 现在只能在它自己的托盘菜单和历史文件里看 | 2026-12-06 |
| dictate | 悬浮窗显示插件的实时文字 | 想在说话时就看到正在出来的字 | 2026-12-06 |

---

## 开放问题（待和用户讨论）

1. ~~用法地图~~（见 `docs/SCENARIOS.md` 和「下一期主阶段」）。
2. ~~端到端加密范围~~：现有设计已经回答了（2026-12-06），见上表「加密范围」。
3. ~~网关协议的稳定性承诺~~（已拍板，见上表「接口稳定性承诺」）。
4. ~~Steam Deck~~：不自己做（2026-12-06），交给现成悬浮工具，见「字幕渲染方向」。
5. **原文和译文是否配对显示**：等在观看平台上看过再定。
6. ~~插件连哪~~：已定（2026-12-06），桌面 App 作为节点开只听本机的接口，插件连它。
7. ~~中继拿用户自己的密钥代调挡不挡「A 的字到 B」~~：不挡（2026-12-06）。密钥、额度是谁付钱的事，不进线路设计；选路只看延迟，安全等级是硬约束。

---

- **App 界面按使用流程收敛**（分支 claude/project-thread-oyk1ue，2026-12-06）：原来七个页签平铺（翻译、模型、悬浮字幕、VRChat、热键、听的人、接口），每次用都要在页签之间拼。现在分两层：
  - 主界面只放每次都要用的：「听懂别人」「让别人听懂我」两个面板（不再用 v1 的「听进来 / 说出去」），每个面板加一块「送到」，列出这一路的结果去哪儿：听懂别人是耳机（一直）、悬浮字幕（开关）；让别人听懂我是 Vox 虚拟麦克风（一直）、VRChat 聊天框、悬浮字幕里也显示（开关）。每行带「设置」直达对应一节。
  - 配一次就不常动的收进「设置」（右上角按钮，左侧导航）：先配好（模型）、送到哪里（悬浮字幕、VRChat 聊天框）、其它（热键、接口）。各节内容没改。
  - 用户看得到的「听进来 / 说出去」一并改掉：热键说明、悬浮字幕路名、预设简介、VRChat 发送内容、观看平台。
  - 技术栈不变（Wails v3 + React 19 + shadcn/ui）；虚拟麦克风仍在 App 音频层 `app/audio`（Linux 用 PipeWire 现建；Windows 以后接 VB-CABLE，按程序采集用 WASAPI 进程回环，不写驱动）。
  - 「听的人」那一行和那一节属于网络送字，随「撤回拉的那一版」一起去掉了，等第二版再加回送到里。
  - 验证：Go 部分只改了文字（gofmt 过）；**前端 TypeScript 构建本机没有依赖，交给 CI；没在真桌面上看过界面。**

## 已知问题

- App 界面收敛：只经 CI 编译，没在桌面上看过；窗口 720 高时「让别人听懂我」面板的「送到」有三行，字幕区会变矮（面板内容超出时整块滚动）。
- App 补齐（第 3 项）：
  - 界面只编译过，没在真桌面上看过；没用真密钥跑过翻译。
  - dashscope 地域自动识别**未真测**：按「密钥在一边被拒（UpstreamAuth）就试另一边」写的，没有国际站密钥验证过；网络错误不记地域，下次重试。识别模型（asr.go）不走地域识别，`auto` 时固定北京站。
  - OpenAI、Gemini 的实时翻译预设**仅对照文档 / SDK，未真测**；它们没公布目标语种列表，界面列 App 的常用语种表并提示「不保证能用」。
  - App 和 `vox` 命令行同时开时后开的那个端口被占，App 只在「接口」页提示。
  - 换密钥会重建 App 的租户；有接口进来的会话在用时拒绝换，没做到不打断地换。
- App 开节点入口：
  - 「接口」页的新界面只编译过，没在真桌面上看过；没用真密钥跑过（只有 echo）。
  - 只在一台机器上联调过（经本机网卡地址），**没跨机器**；不开系统防火墙端口，对方连不上时要自己放行 8787；没有 NAT 穿透，App 还不能挂到常开节点上（不在一个网络时只能路由器转发端口）。
  - 直连是明文 WebSocket，没有通道绑定，跨不可信网络防不了中间人（同「节点 url 直连」那条）。
  - 凭证不限 profile（对方能用你 App 里的全部模型），有效期固定 90 天；名单按机器身份，对方把凭证转授给第三台机器，第三台不在名单里会被拒（有意如此）。
  - 换密钥会重建租户，别的机器进行中的会话会被打断（同本机接口）。
- App 借别的电脑的模型：
  - 「借别的电脑的模型」界面只编译过，没在真桌面上看过；只在一台机器上联调过，**没跨机器**，没用真模型（只有 echo）。
  - 只能直连地址（明文 ws，同「节点 url 直连」那条）；不能经常开节点牵线，不在一个网络时只能路由器转发端口。
  - 选路「没测过的候选先试」：刚借来的电脑如果其实不在线，第一次调用要等连接失败才退回本机（最长等准备超时）。
  - App 里没有「最低安全等级」的设置，借来的电脑都可能被选上（内核支持，界面没做）。
  - 改借用列表会重建租户，进行中的会话会被拒绝改（同换密钥），没做到不打断地换。
  - 对方新加的模型要手动「刷新」才看得到；凭证快到期时只显示日期，不提醒。
- A 说的话推给 B（第二版）：
  - 只在一台机器上联调过（loopback），**没跨机器、没过 NAT**；只用 echo。App 的新开关和远端字幕只编译过，没在真桌面上看过。
  - 中继经牵线连 B 只有命令行用得上：桌面 App 还不能挂到常开节点、也不能经牵线借机器（只能直连地址）。中继可以被 A 的委托要求去连任意地址或任意常开节点（一次调用最多 16 个收字方），只按调用方限了同时推的个数和速度（`nodegw.DefaultLimits`），额度不能从命令行或 App 改。中继到每台收字方的点对点链路闲置 5 分钟才关，闲着的链路不算进推字额度，替很多人推字时会同时开着不少链路，没设上限。
  - 委托续期：续的是那台手上现在的那组收字方（中途改过「送到」就按改后的）；中继换连接失败时旧连接用到过期，到期推不了才作为「没送到」报回 A；B 签给 A 的原凭证到期后续不了，推字照样在那时断。
  - B 还不能自己选语种（已拍板由 B 选，没实现）：B 看到的是 A 那边模型出的字（原文 + A 选的目标语种）；按接收方语种扇出没做。
  - 说话中途改「送到」不换由谁调：中途加的收字方离调模型的那台很远也照样由它推。被调的那台是老版本（不报 `updates`）时中途改不生效，面板显示原因，下次开始说话生效。
  - 中途整组替换时，已经在送的收字方不重连、照旧用原来那一路（委托到期由续期管）。中途加的、要中继替它去连的收字方单独占限额（超了只报那一台没送到）；开始时带的那批占的限额到调用结束才还，中途去掉也不提前还。
  - 会话结束后最后的送字情况最多等推字收尾 3 秒，等不到的照当时报（多半还是「在送」）。App 逐台显示和中途勾选只编译过，没在真桌面上看过。
  - 每次开会话前没有量过的路线按配置顺序排（本机在前），量往返在后台跑；`vox say` 每次是新进程，所以命令行上总先走本机。
- 「测」：
  - 单程按往返折半，不对称的网络会算偏；没对时，量不出单程。
  - 「出第一个字」按第一个文本帧算；只出音频的模型（语音合成）没有这一项。被调的那台在第一个字转发出去之后才报，调用方中途断开就收不到，这次只记整体延迟。
  - 量往返不会自动跑：要调 `Tenant.Probe`（或 HTTP `POST /v1/profiles/{name}/probe`）；什么时候量、多久量一次留给第二版的选路。经别的机器调过之后的整体延迟和 ping 量到的往返各记各的，不互相校正。
  - 联调时发现旧脚本（`vox-node-mp/run.sh` 第 3 步「B 重启变慢后先走一次 B」）在 main 上也偶发失败（5 次 2 次）：B 重启后 A 的旧点对点链路没及时判断出断开，第一次准备失败记一次失败、进冷却，后面都走直连。不是这次改出来的。已修：复用的旧点对点链路握手失败时丢掉重连再试一次（先随「送和选」合入，回退后单独补回）；补回后没再跑那个多进程脚本。
- 跨机器调模型：只在一台机器上联调过（loopback），**跨机器、NAT 后面的点对点没测**；可配 STUN，没有 TURN（这一期不做）。节点入口按调用方限了同时调用数和推字（`nodegw.Limiter`），额度写死在默认值里。
- 节点 `url` 直连用明文 ws 时没有通道绑定，防不了中间人，跨网络要用 wss；只有 WebRTC 链路把 DTLS 指纹绑进了握手。
- 选路只在开会话时选，会话中途不换路；准备时间（连远端、牵线）不算进延迟；profile 列表里路线的安全等级报的是候选里最弱的那个。远端拒绝凭证时，调用方自己网关回的是 502（上游错误），不是 401 / 403。pion 在没有 IPv6 的机器上会打 mDNS 的告警日志，不影响连接。
- dashscope 语音识别**完全没真测**（没有可用密钥）：run-task 的 `language_hints` 参数名只来自 dictate 的清单；qwen-audio-3.x 原生接口是否认 `asr_options` 没把握；Realtime 识别的用量没解析；录音文件转写只按文档写了 OSS 上传和轮询。拿到密钥后五种接口各跑一次。
- 兼容转写会话：只用 echo 的 `asr` 模式打通过，没接真识别模型跑过。VAD 模式下 driver 不报用量时，completed 的时长按上次 completed 以来送进去的音频算，可能带上下一句的开头；不发 `input_audio_buffer.speech_started / stopped`（模型不报说话起止）；客户端断开时直接取消会话，没定稿的那句丢掉。
- 「流与凭证」：只在一台机器上联调过（loopback 和本机网卡），**跨机器、NAT 后面的直连没测**；`streamrtc` 只收本机地址候选，命令行没开 STUN/TURN 配置（这一期不做 TURN）。浏览器端没测（网页客户端暂缓）。
- 「流与凭证」的中继：任何人都能往中继转发新流、没有限频 / 连接数 / 存活时间限制（第 2 项只留钩子，不做官方服务的登录）。订阅一个还没转发上来的流立即回「没有这个流」，不等待；最后一条发布链路断开时中继上的流立刻关闭、订阅方被断开，没有宽限期。所有者转发用的凭证默认 24 小时，到期中继断开链路，靠调用方重连（`voxstream publish` 会自动重连）；重连时所有者把完整撤销名单重发给中继。
- 「流与凭证」的加密流里，非所有者用 `Uplink` 往里发帧要事先拿到流密钥（选项里给），也就是说加密流里的发布权等于能解密；所有者不会把密钥包给只有发布权的连接。
- 「流与凭证」：换密钥时信封逐个成员发（每个约 1.2 KB），成员多了开销线性增长；这是有意不上 MLS 的代价，房间规模大了再看。新纪元的帧比密钥帧先到时订阅端最多缓 128 帧、3 秒，超出丢弃计数。
- 「流与凭证」：握手验凭证允许 30 秒时钟偏差，但到期断开按凭证上的时间准点执行，所以一张「按偏差算还没过期」的凭证会握手成功后立刻被断开（行为正确，只是错误时机不一致）。凭证绑定持有者靠握手里的身份证明，单独的 `HolderProof` / `CheckHolder` 接口目前协议没用到。
- 阿里云约 60 秒没有语义结果就断开，靠退避重连兜底；长时间运行未验证。
- 3.5 模型（指定源语言时用）免费额度已用完。
- OpenAI / Gemini 的结束原因与错误分类全部只对照文档 / SDK：OpenAI 的 error 事件没有官方的「可恢复 / 致命」清单，按「之后服务端关不关连接」判断；Gemini Live 的关闭码官方没写，按 RFC 6455 含义 + 关闭原因里的规范状态名猜（1008 一律当 403，实际可能是模型不存在或额度用尽）；Gemini 的 FAILED_PRECONDITION、OpenAI 的账单类 429 归 403 是我们的判断（官方说重试没用），不是 SDK 的映射；Gemini 翻译模型会不会发 turnComplete 不知道。
- 上游错误分类只真测到 Arrearage（欠费）一种；其余错误码、dashscope 的 finish_reason = length / content_filter、livetranslate 的 response.done status 都只对照了官方 SDK 源码与测试样例。`incomplete` + `max_output_tokens` / `content_filter` 是按 OpenAI Realtime 同名字段认的，SDK 里没有样例。流式输出到一半出错的路径只有单测（SDK 样例），没实测到。命中 stop 序列时上游只说 stop，Anthropic 格式报 end_turn 而不是 stop_sequence。
- 欠费账号连阿里云实时翻译：握手、session.update、session.finish 都正常（2026-12-06 实测），不回 Arrearage——欠费是否会在出译文时才报错还不知道。livetranslate 的 error 事件目前一律当致命错误断开会话（官方 SDK 把它当可恢复），待续费后看真实行为再定。
- 计费钩子的 dashscope 用量字段没真测：续费后跑一次实时翻译，看 `response.done` 的 usage 是否和文档一致（复数 `*_tokens_details`、累计值、输入 text_tokens 是否真不计费）。流式对话中途取消时上游的 usage 还没回来，记为 `ErrNoUsage`（上游可能已计费）。
- **阿里云账号欠费**（2026-12-06 发现并复核，所有调用回 Arrearage，App 的实时翻译也会受影响，需用户续费），Responses / Messages 的成功路径（含多轮）还没真测；续费后跑一遍 SDK 脚本即可。
- Realtime 兼容接口：不发 turn_end 的 driver，`response.cancel` 后马上 `response.create` 时，模型还没吐出来的打断残余会落进新 response（没有边界可等，只能丢掉已经到了的）；发 turn_end 的 driver 没这个问题。turn_end 不带轮次 ID，一条连接要先见过一次 turn_end 才停用「安静 1 秒」兜底，所以发 turn_end 的 driver 第一轮仍可能被 1 秒停顿切开；上游若让两段译文的 response 交错（SDK 和文档都没说会不会），按字幕 ID 切开的 response 可能被上一段的 turn_end 提前收尾。客户端断开时会话直接取消（不等模型把剩下的输出说完）。
- `/v1/realtime/translations`：增量只追加，qwen3.5 livetranslate 改写已出的字时那一句后续增量停发（接口没有定稿事件可补）；elapsed_ms 不填；expires_at 回 0（Vox 会话不过期）；原文语种只能走 `?params={"source_language":…}`。openai-node 的翻译客户端只认 https，直连本机明文 Vox 要自己加 TLS。
- 兼容接口只传文本：`/v1/models` 列出的 input_modalities 是上游模型的能力，带图片的请求目前回 400。
- Anthropic 格式的 `/v1/messages/count_tokens` 没做（Vox 没有上游模型的分词器，估不准，宁可不给）；浏览器里的 Anthropic SDK 要的 CORS 头（anthropic-version 等）也没放行。Anthropic 格式的 `/v1/models` 不给 `capabilities`，`deprecated_at` / `retires_at` 一律 null（目录里没有这些日期），排序按 profile 名而不是 Anthropic 的「新发布的在前」。
- VRChat 的 2 秒间隔、typing 不计入频率限制都是推断（官方文档没写数字），要在真 VRChat 里验证一次，顺便看 144 个中文字是否在 9 行内。两路都开时句子可能合进同一条消息，没有区分标记。
- 窗口激活只在 sway 上验证过，KDE / GNOME 没真测。两个 Vox 进程（App + voxpipe）同时首次建虚拟麦克风，极小概率各建一份。
- App 的 `-record` 只编译过没实跑；App 录制不带音频。
- 悬浮窗盖在全屏游戏之上只有 KWin 维护者的说法（KDE bug 510544：要盖住全屏就用 overlay 层，我们用的就是它），沙盒里没放全屏窗口测过。
- 真悬浮窗只在没有显卡的无头 sway 里跑过：有显卡的真机（用户的 KDE）上的 CPU、帧率没测；KDE 的真实画面也还没看过（见 P0 第 3 项）。性能只量了 1920×1080、单屏；高刷屏、多屏、4K 没测。WebKitGTK 2.52（Ubuntu 24.04 沙盒），用户机器版本可能不同。
- 「没有显卡就关掉悬浮窗硬件加速」只看有没有 `/dev/dri/renderD*`：有渲染节点但驱动不支持（只能走软件 GL）的机器判断不出来，会走慢路，那时可设 `VOX_OVERLAY_GPU=never`。
- 动态效果（平滑程度、动画观感）只看了帧率统计和截图，没有人眼看动画；film 预设在 game-night 上大半时间是空的（整句定稿才显示、说完 3 秒就消失，而这份录制的句子被模型切得很碎），是预设本身的行为，没改。
- qwen3.8 livetranslate 只追加、从不改写已出的字，所以「改口过渡」这个显示维度在样例上看不出差别；能改写的老模型已下线。
- 排查参数 `-listen` 自动开始时，前端面板显示「未开始」，但字幕照常出。
- 原文字号小又开描边时笔画发糊——样式本身的结果，不做特调。
- Chat Completions 没认领的字段原样透传给 driver（`response_format`、`reasoning_effort`、`seed`……），不像 Responses / Messages 那样一律 400。**定为有意设计**（2026-12-06）：Chat 本身就是 OpenAI 形状，dashscope 兼容模式认得这些参数，上游不认时会回 400 并如实映射；改成白名单反而会误拒客户端常带的无害字段。
- CORS 预检只放行 `Authorization, Content-Type, X-Vox-Protocol`：浏览器里不能用 `x-api-key`、`X-Vox-Tenant`（选不了租户）。
- 自家协议（试验）的粗糙处，改协议版本时一并处理：`/v1/rtc/offer` 不能带 `params` / `thread`；wsgw / rtcgw 升级前的错误是纯文本（httpgw 是 JSON）。

