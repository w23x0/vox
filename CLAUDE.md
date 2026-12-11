# Vox 开发约定

Vox v2 是用 Go 写的模型调用底座和网络底座（本机与中继部署共用同一颗内核），加各系统的客户端外壳；目前只有 Linux 桌面外壳的原型（`app/`，Wails v3 + React）。开工前先读：

1. `docs/adr/`：已采纳的设计决定（以这里为准）。`docs/ROADMAP.md` 是旧的现状记录，只作参考。
2. `docs/SCENARIOS.md`：实际使用场景与语音路线。
3. `docs/dev/`：开发者文档（快速开始、鉴权、兼容接口、协议、driver）。

## 目录

| 目录 | 内容 |
|---|---|
| `contract` | 帧、Kind、Call、Usage、TurnEnd 等契约类型（零外部依赖） |
| `engine` | 租户、会话生命周期、选路、计费钩子 |
| `hub` / `queue` | 一对多扇出、有界帧队列 |
| `drivers/*` | `dashscope`（阿里云；ASR 只真测过 `qwen-audio-3.1-asr-flash`）、`openai`、`gemini`（均仅对照 SDK/文档，未真测）、`echo` |
| `gateway/*` | `compatgw`（OpenAI / Anthropic 兼容接口，承诺稳定）、`httpgw`/`wsgw`/`rtcgw`（自家协议 0.x，试验）、`nodegw`（节点入口与牵线）、`peergw`（熟人 talk）、`entry`（本机入口组装，cmd/vox 和 App 共用） |
| `stream` / `node` | 机器身份、能力凭证、撤销名单、Conn 传输封装（WS/WebRTC）；节点协议（握手、talk）与信令牵线 |
| `catalog` | 模型目录与价格快照 |
| `media` | Opus（cgo 调 libopus）、纯 Go 重采样 |
| `cmd/vox` | 内核命令行；`cmd/voxprobe` 调试客户端 |
| `app` | 桌面 App（独立 `go.mod`），`app/frontend/src/caption` 为与 Wails 解耦的字幕显示引擎；`captionbus`（外壳里唯一一份字幕）、`pluginapi`（本机插件接口）、`pluginhost`（独立插件的安装与启停）、`pairing`（熟人配对的 Core：名单、节点入口、talk） |
| `plugins/*` | 随 App 附带的独立插件（`vrchat`、`pairing`），`plugins/build.sh` 编进 App 旁边的 `plugins/` |

## 构建与测试

内核：

```sh
sudo apt-get install -y libopus-dev     # media/opus 需要；没有时用 -tags noopus 或 CGO_ENABLED=0
go vet ./... && go test ./... && CGO_ENABLED=0 go build ./...
go run ./cmd/vox                         # 默认带 echo 模型，不需要任何密钥
```

App（依赖见 `.github/workflows/ci.yml`）：

```sh
sudo apt-get install -y pkg-config libgtk-3-dev libwebkit2gtk-4.1-dev libgtk-layer-shell-dev libopus-dev
go install -tags gtk3 github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0
cd app && wails3 generate bindings -ts -i -f '-tags gtk3'
(cd frontend && npm ci && npm run build)
go vet -tags gtk3 ./... && go test -tags gtk3 ./... && go build -tags gtk3,production .
```

## 工程约束

- **设计流程**（见 `docs/adr/0001-design-process.md`）：按 C4 从外到内一层层讨论（上下文 → 容器 → 组件和技术选型），一次只讨论一层，这一层没定不写代码；用户同意的决定记进 `docs/adr/`，边想边说的话不算决定。现有代码和 `docs/ROADMAP.md` 只是现状参考，不是设计依据。
- **先对齐设计再写代码**：不为低概率或极低收益的边缘场景叠加多层协议（例如多跳委托、动态续期、复杂分布式选路）。
- **诚实区分验证层级**：`echo` + loopback 单测只证明代码逻辑自洽，不等于真机 / 真模型 / 跨网络可用。未真测项必须直白标明，不包装成「已全量跑通」。验证以编译、vet、单测为主；不为测试购买厂商密钥，不在用户真实桌面上测试。
- **文档保持精简**：`docs/ROADMAP.md` 只记录当前有效约束、清晰目标和真实缺口，不堆砌历史辩论过程和冗长自我辩解。
- **没有厂商密钥时**：driver 对照官方 SDK 实际字节和文档样例验证，代码里明确标注「仅对照文档 / SDK，未真测」。
- **不支持的参数和事件明确报错**，不要悄悄忽略。
- **密钥**：不提交任何密钥；存在权限 600 的配置文件或本地 `.env` 里（见 `docs/adr/0002-key-storage.md`）。
- **提交**：只 add 具体文件，不用 `git add -A` / `git commit -a`。提交信息用中文，简明说明做了什么、为什么。
- v1（分支 `legacy/v1-rust`）已归档，不参考它的代码和设计。
