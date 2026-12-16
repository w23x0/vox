# Vox 开发者文档

给想接入 Vox 内核的人：用现成的 OpenAI / Anthropic 客户端调它、读它的字幕、直接说它的网关协议，或者给它写一个新 driver。

## 接口一览

| 接口 | 版本 | 文档 |
|---|---|---|
| 兼容接口：`/v1/chat/completions`、`/v1/responses`、`/v1/messages`、`/v1/models`、`/v1/realtime`、`/v1/realtime/translations` | 跟着 OpenAI / Anthropic 的格式走 | [compat.md](compat.md) |
| 字幕快照格式（captionfeed） | `v1` | [captionfeed.md](captionfeed.md) |
| 自家网关协议：`/v1/unary`、`/v1/stream`、`/v1/ws`、`/v1/rtc/offer`、`/v1/profiles`、`/v1/sessions` | `0.1` | [protocol.md](protocol.md) |
| driver 接口（`contract` 包） | 内部接口，随代码变 | [drivers.md](drivers.md) |

网关鉴权见[鉴权与令牌](auth.md)。嵌入本机 Go 服务时，参见[插件接口](plugins.md)和[多人协作](collaboration.md)。

## 快速开始

不需要任何厂商密钥：内核默认带一个 `echo` profile，输入什么回什么，整条链路（鉴权、兼容接口、流式、Realtime、WebSocket）都能拿它调。需要 Go 1.27+。

```sh
go run ./cmd/vox      # 没装 libopus 开发包时：CGO_ENABLED=0 go run ./cmd/vox（只少了 WebRTC 音频）
```

它监听 `127.0.0.1:8080`，首次启动在 `~/.config/vox/token` 生成本机令牌。另开一个终端：

```sh
export VOX_TOKEN=$(cat ~/.config/vox/token)
curl -s localhost:8080/v1/chat/completions -H "Authorization: Bearer $VOX_TOKEN" \
  -d '{"model":"echo","messages":[{"role":"user","content":"你好"}]}'
```

回来的 `choices[0].message.content` 就是 `你好`。官方 SDK 的写法见 [compat.md](compat.md)。

echo 的行为（`drivers/echo`）：

- Unary / 流式：把输入里的文字按顺序回出来（system 消息也算）；参数 `max_tokens: N` 时截到 N 个字符，结束原因报 `length`。
- Duplex：逐帧原样回送（音频也是）；每回一个文本帧发一次 `turn_end: stop`，回送 `interrupt` 后发 `interrupted`。

环境里有 `DASHSCOPE_API_KEY` 时，默认租户还会多出 `qwen`（qwen-flash 文本）和 `livetranslate`（实时翻译）两个 profile。

## 配置

`-config` 给一份租户配置就不再用内置默认值：

```json
{"tenants":[{"id":"local","max_sessions":100,"profiles":{
  "echo":    {"driver":"echo"},
  "echo16k": {"driver":"echo","config":{"audio":{"codec":"pcm16","rate":16000,"channels":1}}},
  "qwen":    {"driver":"dashscope","config":{"model":"qwen-flash"}}
}}]}
```

`echo16k` 假装成要 16 kHz 音频的模型，用来测网关的重采样（Realtime 进出都是 24 kHz）。各 driver 的配置项见 [drivers.md](drivers.md)。

常用参数：

| 参数 | 缺省 | 说明 |
|---|---|---|
| `-addr` | `127.0.0.1:8080` | 监听地址 |
| `-config` | 无 | 租户配置；不给就用内置的单租户 `local` |
| `-tenant` | `local` | 请求没带 `X-Vox-Tenant` 时用的租户 |
| `-token-file` | `~/.config/vox/token` | 本机令牌文件，见 [auth.md](auth.md) |
| `-allow-origin` | Discord 三个域名 | 追加放行的浏览器 Origin，可重复 |
| `-ice-server` | 无 | WebRTC 的 STUN / TURN URL，可重复；TURN 凭据写在配置文件的 `webrtc.ice_servers` 里 |

### Go 宿主如何固定已选模型

如果确认模型后还要等协商、用户输入或首帧，用 `binding, ok := tenant.BindProfile(name)` 取得[直连模型绑定](../../engine/binding.go)。检查 `ok` 和 `binding.Info()` 后，使用同一绑定的 `Open(ctx, options)` 或 `IssueToken(ctx, options)`。打开会话时 `options.Profile` 要与绑定名一致。路线包含多个候选，不能直接绑定。

每次成功的 `Tenant.Replace` 都会重新打开模型。旧绑定随即失效，即使配置文字相同，驱动也可能读到了新密钥。等待期间遇到替换，请重新选择并核对权限。替换失败时原绑定继续有效。已打开的会话仍用原模型，直到各自结束。

同一租户内，可用 `binding.Generation()` 和名称区分不同版本的缓存。版本号不代表调用权限。每次成功重载都重新统计候选耗时、失败次数和厂商握手耗时。旧会话在替换后结束，也只更新它所用版本的统计。

## 验证

```sh
go vet ./... && go test ./...
CGO_ENABLED=0 go build ./...
go run ./cmd/voxprobe ws          # 对着运行中的内核跑 WebSocket 回环
```

更完整的 SDK 真测脚本在 `gateway/compatgw/testdata/`（openai / anthropic Python SDK、openai-node、浏览器写法的 WebSocket），都打 echo，不需要密钥。
