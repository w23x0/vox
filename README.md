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
drivers/dashscope/  阿里云百炼 OpenAI 兼容接口：文本 Unary + SSE 流式
gateway/            网关共用的线上格式（JSON 帧、二进制帧头）与租户解析
gateway/httpgw/     HTTP：控制面 + /v1/unary + /v1/stream（SSE）
gateway/wsgw/       WebSocket：二进制音频帧 + JSON 控制帧，支持旁听已有会话
gateway/rtcgw/      WebRTC（Pion v4）：HTTP offer/answer 信令，Opus RTP 原样进出，DataChannel 走控制
cmd/vox/            可执行入口
cmd/voxprobe/       手工冒烟客户端（WebSocket / WebRTC 回环）
```

## 如何运行

需要 Go 1.27+。

```sh
go build -o bin/ ./cmd/...
set -a; . ./.env; set +a          # 可选：有 DASHSCOPE_API_KEY 时才会出现 qwen profile
./bin/vox -addr 127.0.0.1:8080

curl -s localhost:8080/v1/profiles
curl -s -X POST localhost:8080/v1/unary  -d '{"profile":"echo","input":"hi"}'
curl -s -X POST localhost:8080/v1/unary  -d '{"profile":"qwen","input":"你好"}'
curl -sN -X POST localhost:8080/v1/stream -d '{"profile":"qwen","input":"数到五"}'

./bin/voxprobe -addr 127.0.0.1:8080 ws    # WebSocket 回环 + 旁听
./bin/voxprobe -addr 127.0.0.1:8080 rtc   # WebRTC 回环

go test ./...
```

多租户：`./bin/vox -config tenants.json`，格式为
`{"tenants":[{"id":"a","max_sessions":100,"profiles":{"qwen":{"driver":"dashscope","config":{"model":"qwen-plus"}}}}]}`，
请求用 `X-Vox-Tenant` 头选择租户（骨架阶段尚无鉴权）。
