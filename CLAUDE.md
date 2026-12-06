# Vox 开发约定

Vox v2 是用 Go 写的模型调用内核，加一个 Linux 桌面 App（`app/`，Wails v3 + React）。开工前先读：

1. `docs/ROADMAP.md`：「已拍板的决定」是约束，「下一期主阶段：多人互通」是当前要做的工作项。
2. `docs/SCENARIOS.md`：使用场景和语音路线，以及按两个方向看各应用怎么接。
3. `docs/dev/`：开发者文档（快速开始、鉴权、兼容接口、协议、driver）。

## 目录

| 目录 | 内容 |
|---|---|
| `contract` | 帧、Kind、Call、Usage、TurnEnd 等契约类型 |
| `engine` | 会话生命周期、钩子、计费 |
| `hub` / `queue` | 一对多扇出、订阅者队列 |
| `drivers/*` | dashscope（阿里云，唯一真测过的；语音识别部分未真测）、openai、gemini（仅对照官方 SDK / 文档）、echo、node（远端 Vox 节点当上游） |
| `gateway/*` | HTTP / WS / WebRTC 自家协议（试验，0.x），`compatgw` 兼容 OpenAI / Anthropic 格式（承诺稳定），`nodegw` 节点入口与牵线，`entry` 本机入口组装（cmd/vox 和 App 共用） |
| `stream` / `node` | 机器身份、凭证、帧加密与流；节点间调用协议和牵线 |
| `catalog` | 模型目录与价格 |
| `media` | Opus（cgo 调 libopus）、重采样 |
| `cmd/vox` | 内核命令行；`cmd/voxprobe` 调试客户端 |
| `app` | 桌面 App（独立 go.mod），`app/frontend/src/caption` 是与 Wails 解耦的字幕显示引擎 |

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

## 约定

- **验证要和改动相称**：编译 + 单测 + 本机多进程联调就够。不搭重型沙盒，做不了的验证（没有密钥、没有 Windows）在说明里写清楚没测，不要用假的上游 mock 冒充真测。
- **没有厂商密钥**：新 driver 对照厂商官方 SDK 实际发出的请求和官方文档样例来验证，样例注明出处，代码里标「仅对照文档 / SDK，未真测」。
- **不要硬对齐外部标准**：外部格式当查漏清单，不当对齐目标。兼容接口是例外（它的目的就是兼容）。
- **不支持的参数和事件明确报错**，不要悄悄忽略。
- **密钥**：不提交任何密钥。本地开发的密钥放 `.env`（已 gitignore）或系统钥匙串，代码只从环境变量 / 钥匙串读取。
- **提交**：只 add 具体文件，不要 `git add -A` / `git commit -a`。提交信息用中文，写清楚做了什么、为什么。
- **文档和注释用中文**，简洁，讲「为什么」。
- **完成一项就更新 `docs/ROADMAP.md`**（「已完成」「已知问题」），未测到的地方写进「已知问题」。
- v1（分支 `legacy/v1-rust`）已归档，不参考它的代码和设计。
