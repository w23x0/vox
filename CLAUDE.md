# Vox 开发约定

接手、压缩后续做或分派子任务时，先读 [AGENTS.md](AGENTS.md)。它只记代码里看不出来的用户决定，和代码对不上时先问用户。

Vox 以 Go 模型调用和网络底座库为主，同一份库可在个人设备和服务器上运行。`app/` 是独立 Go 模块，保留音频、热键、插件宿主、桌面服务和命令行工具 `voxpipe`。桌面窗口前端在 [`app/ui`](app/ui)，用 Electron + TypeScript，只通过本机套接字向 `voxd` 要数据；后端接口见 [本机插件接口](docs/dev/plugins.md)。

设计以代码为准，不另写设计文档或路线图。目录结构见 `README.md`；`docs/dev/` 是给外部使用者的接口说明（快速开始、鉴权、兼容接口、协议、driver）。

## 构建与测试

底座库：

```sh
sudo apt-get install -y libopus-dev     # media/opus 需要；没有时用 -tags noopus 或 CGO_ENABLED=0
go vet ./... && go test ./... && CGO_ENABLED=0 go build ./...
go run ./cmd/vox                         # 默认带 echo 模型，不需要任何密钥
```

`app/`（独立模块，纯 Go）：

```sh
cd app && go vet ./... && go test ./...
./build.sh        # 重编 voxd 和全部插件到 app/bin/，窗口联调前必跑
```

窗口前端（`app/ui/`，Electron + TypeScript + Vite）：

```sh
cd app/ui && npm install && npm run typecheck && npm run build
npm start          # 先启动 voxd
```

插件联调测试需要 Python 3。使用临时配置、模拟设备和本机回环，无需厂商密钥。

## 工程约束

- **先对齐设计再写代码**：不为低概率或极低收益的边缘场景叠加多层协议（例如多跳委托、动态续期、复杂分布式选路）。
- **诚实区分验证层级**：`echo` + loopback 单测只证明代码逻辑自洽，不等于真机 / 真模型 / 跨网络可用。未真测项必须直白标明，不包装成「已全量跑通」。验证以编译、vet、单测为主；不为测试购买厂商密钥，不在用户真实桌面上测试。
- **没有厂商密钥时**：driver 对照官方 SDK 实际字节和文档样例验证，代码里明确标注「仅对照文档 / SDK，未真测」。
- **不支持的参数和事件明确报错**，不要悄悄忽略。
- **旧代码**：包注释里标了「旧原型」的，是在设计想清楚之前写的。不往上加新需求；用到它或出了问题时按标准流程重构，重构完去掉标记。`grep -rn 旧原型` 就是剩下的清单，只减不增。
- **密钥**：不提交任何密钥；存在权限 600 的配置文件或本地 `.env` 里，不用系统钥匙串。
- **讲代码**：用户还在学 Go / TS。讲改动时带着看相关代码，从基础讲起。
- **提交**：用户看过改动、同意后再提交。只 add 具体文件，不用 `git add -A` / `git commit -a`。提交信息用中文，简明说明做了什么、为什么。
- 旧的 Rust 项目（重写前，分支 `legacy/v1-rust`）已归档，不参考它的代码和设计。
