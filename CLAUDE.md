# Vox 开发约定

Vox v2 是用 Go 写的模型调用底座和网络底座：节点和节点之间、节点和模型服务商之间传信息流（文字、声音、图片……）。同一颗内核既跑在用户自己的电脑上，也能部署在服务器上；用户电脑上再加各系统的客户端外壳，目前只有 Linux 桌面外壳的原型（`app/`，Wails v3 + React）。

设计以代码为准，不另写设计文档或路线图。目录结构见 `README.md`；`docs/dev/` 是给外部使用者的接口说明（快速开始、鉴权、兼容接口、协议、driver、插件）。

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

- **先对齐设计再写代码**：不为低概率或极低收益的边缘场景叠加多层协议（例如多跳委托、动态续期、复杂分布式选路）。
- **诚实区分验证层级**：`echo` + loopback 单测只证明代码逻辑自洽，不等于真机 / 真模型 / 跨网络可用。未真测项必须直白标明，不包装成「已全量跑通」。验证以编译、vet、单测为主；不为测试购买厂商密钥，不在用户真实桌面上测试。
- **没有厂商密钥时**：driver 对照官方 SDK 实际字节和文档样例验证，代码里明确标注「仅对照文档 / SDK，未真测」。
- **不支持的参数和事件明确报错**，不要悄悄忽略。
- **注释**：只写代码自己说不出的（为什么、约束、未真测）；不复述代码，不记历史和讨论状态（那是提交信息的事）。改到哪清到哪，不专门大扫。
- **密钥**：不提交任何密钥；存在权限 600 的配置文件或本地 `.env` 里，不用系统钥匙串。
- **提交**：只 add 具体文件，不用 `git add -A` / `git commit -a`。提交信息用中文，简明说明做了什么、为什么。
- v1（分支 `legacy/v1-rust`）已归档，不参考它的代码和设计。
