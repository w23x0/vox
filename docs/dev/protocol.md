# 自家网关协议（试验）

> **试验性，当前版本 `0.1`。** 做中继时还会改，不承诺兼容。要稳定就用[兼容接口](compat.md)。

外部进程直接和内核说话的协议：HTTP（`gateway/httpgw`）、WebSocket（`gateway/wsgw`）、WebRTC（`gateway/rtcgw`），帧格式在 `gateway/gateway.go`。比兼容接口低一层：直接收发内核的帧，能拿到字幕快照、控制帧、旁听别人的会话。

## 版本号

| | |
|---|---|
| 当前版本 | `0.1`（`gateway.ProtocolVersion`），稳定级别 `experimental` |
| 服务端怎么告诉你 | 自家协议的每个响应（含 `/healthz`、WebSocket 握手、WebRTC answer）带 `X-Vox-Protocol: 0.1`；`GET /v1/protocol` 回 `{"version":"0.1","stability":"experimental","binary_frame":1}` |
| 客户端怎么声明 | 请求头 `X-Vox-Protocol: 0.1`，或查询参数 `?vox_protocol=0.1`（浏览器 WebSocket 设不了头）。不兼容时回 400 `{"error":…,"protocol":{…}}`，不进入会话。不声明就不检查。 |
| 兼容规则 | 0.x 期间主、次版本都相同才算兼容（`0.1` ≠ `0.2`），修订号忽略；1.0 起只看主版本。只加可选字段、新控制帧不改版本号——客户端要忽略不认识的字段和控制帧。 |

`binary_frame` 是二进制帧头第一个字节的版本，和协议版本分开：协议换版本不一定动帧头。

兼容接口（`/v1/chat/completions` 等）不带 `X-Vox-Protocol`，也不看它。

```sh
curl -si localhost:8080/healthz | grep -i x-vox-protocol         # X-Vox-Protocol: 0.1
curl -s localhost:8080/v1/protocol -H "Authorization: Bearer $VOX_TOKEN"
```

## 帧

内核里流动的唯一数据单元（`contract.Frame`）：

| 字段 | 含义 |
|---|---|
| `kind` | `audio` / `text` / `image` / `control` |
| `seq` | 同一来源、同一 kind 内单调递增，从 1 起；0 = 未编号。看到跳号就是丢了。 |
| `ts` | 媒体时间（微秒），0 = 未设置 |
| `codec` | 载荷编码；控制帧里放的是**控制名** |
| 载荷 | JSON 里 text / control 帧放 `text`，其余放 `data`（base64） |

JSON 形式（文本 / 控制帧走它）：

```json
{"kind":"text","seq":1,"ts":3299,"codec":"text","text":"hi"}
```

客户端发帧时 `seq`、`ts` 可省略；`text` 帧不给 `codec` 时按 `text`。

二进制形式（音频 / 图片走它，大端）：

```
[0]        版本 = 1
[1]        kind（1 audio, 2 text, 3 image, 4 control）
[2:10]     seq  uint64
[10:18]    ts   int64（微秒）
[18]       codec 长度 N
[19:19+N]  codec（ASCII）
[19+N:]    载荷
```

**codec**：`text`（UTF-8）、`message`（一条对话消息的 JSON：`{"role":"user","content":[{"type":"text","text":"…"}]}`）、`caption`（字幕快照的 JSON：`{role, id, ref?, text, final}`，语义同[字幕快照格式](captionfeed.md)，只是没有 `t` / `stream`）、`pcm16`（16 位小端 PCM，采样率看 profile 的 `spec`）、`opus`、`png`、`json`。

**控制帧**（`kind: control`，`codec` 是控制名，`text` 是载荷）：

| 名字 | 方向 | 含义 |
|---|---|---|
| `session` | 服务端 → | 会话已建立 / 已订阅，载荷是会话 ID。WebSocket 和 DataChannel 上的第一帧。 |
| `end` | → 服务端 | 输入结束 |
| `interrupt` | → 服务端 | 打断当前输出（Duplex 下用户插话） |
| `ready` | 服务端 → | 上游连接已就绪（需要握手的 Duplex 模型才发） |
| `turn_end` | 服务端 → | 一轮输出结束，载荷 `{"reason":"stop|length|content_filter|interrupted|error","code"?,"message"?}`；空载荷 = `stop`。Unary / 流式只发一次，Duplex 每轮一次。不发的 driver 也合法。 |
| `thread` | 服务端 → | 新的续接句柄（目前没有组件产生） |
| `error` | 服务端 → | 会话因错误结束，载荷是错误文本 |

## HTTP（`httpgw`）

| 路由 | 说明 |
|---|---|
| `GET /healthz` | `ok`，不要令牌 |
| `GET /v1/protocol` | 协议版本 |
| `GET /v1/profiles` | 当前租户的 profile：`[{name, driver, spec?}]`，`spec` 里有 `modes`、`audio_in` / `audio_out`（`{codec, rate, channels}`）、`upstream` |
| `POST /v1/profiles/{name}/probe` | 量本机到 `name` 背后每台机器的往返（路线就量它所有经别的机器的候选），记进选路统计；回 `[{profile, node, rtt?, error?}]`（`rtt` 纳秒）。全在本机调的回 422。路线候选的统计（`GET /v1/profiles` 里 `route.candidates`）另有 `model`（调模型那台出第一个字，纳秒）和 `rtt`。 |
| `GET /v1/sessions` | 进行中的会话 |
| `GET /v1/sessions/{id}` | 一个会话的信息：`via`（路线选中的候选）、`node`（调模型的机器）、`security`；带代送的还有 `legs`（`{up, model, down:{听的人: 纳秒}}`，三段单程） |
| `DELETE /v1/sessions/{id}` | 取消一个会话 |
| `POST /v1/unary` | 请求 `{"profile","input","params"?,"thread"?,"deliver"?}`；响应 `{"session","text","frames":[…],"info":{…}}`（`info` 同上）。超时 2 分钟。 |
| `POST /v1/stream` | 同上，响应是 SSE：每帧一个 `event: frame`（data 是 JSON 帧），最后 `event: done`（data 是 `{}` 或 `{"error":…}`）。响应头 `X-Vox-Session`。 |

`input` 作为一个纯文本帧送进去；`params` 原样交给 driver；`deliver` 见下面「把字直接送给听的人」。错误回 `{"error":"…"}`，状态码同[兼容接口的错误表](compat.md#错误)。

```sh
curl -s localhost:8080/v1/unary -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"echo","input":"hi"}'
curl -sN localhost:8080/v1/stream -H "Authorization: Bearer $VOX_TOKEN" -d '{"profile":"echo","input":"hi"}'
```

### 把字直接送给听的人（`/v1/captions`）

「B 直接看 A 的字」（SCENARIOS 第 9 节）：本机持有字幕流，选中的中继调完模型把字直接写进流，听的人在中继上看，字不绕回本机。中继要对方用 `vox -node -relay` 开着、本机经它直连调模型（`node` driver 的 `url`）。

| 路由 | 说明 |
|---|---|
| `GET /v1/captions` | 本机的字幕流：`[{id, addr, sealed, listeners:[{machine, name, not_after, added}], members}]` |
| `POST /v1/captions` | 建一条：`{"id"?, "plain"?}`（缺省随机 ID、加密），回 201 |
| `GET` / `DELETE /v1/captions/{id}` | 看 / 删一条（删了听的人全断） |
| `POST /v1/captions/{id}/listeners` | 加听的人：`{"machine", "name"?, "profile"?, "ttl"?}`。`machine` 是对方的 `vox id`；`profile` 是你要用的模型或路线，邀请里列它背后能代送的中继（缺省列全部）；`ttl` 是 Go 时长（缺省 720h）。回 `{listener, invite, relays}`，没有能代送的中继回 422。再加一次同一个人只改名字，凭证不换 |
| `DELETE /v1/captions/{id}/listeners/{machine}` | 撤销：踢掉他，加密流换一把密钥，回 204 |

开会话时带上流 ID：`/v1/unary`、`/v1/stream` 请求体里 `"deliver":"<id>"`，`/v1/ws` 加 `&deliver=<id>`。路线只在能代送的候选里选（按 A → 中继 + 出第一个字 + 中继 → 听的人的平均），选了谁、三段多长看 `GET /v1/sessions/{id}`。流不存在 404，路线里没有能代送的候选 422。

字幕流在中继上跨调用留着：一问一答连着调也行，听的人在两次调用之间不掉线。最后一次调用结束 10 分钟后本机断开到那台的链路（中继那边 30 分钟没有新调用也会清掉），听的人随之断开，下次调用时自己重找；换了一台中继调，旧那台上闲着的流马上关掉，听的人去新那台。

```sh
id=$(curl -s localhost:8080/v1/captions -H "Authorization: Bearer $VOX_TOKEN" -d '{}' | jq -r .id)
curl -s localhost:8080/v1/captions/$id/listeners -H "Authorization: Bearer $VOX_TOKEN" -d "{\"machine\":\"<B 的 vox id>\",\"profile\":\"r\"}" | jq -r .invite
# 把邀请发给 B，B 运行：vox listen -invite <邀请>
# A 开会话：ws://127.0.0.1:8080/v1/ws?profile=r&deliver=$id
```

## WebSocket（`wsgw`）

```
GET /v1/ws?profile=<名字>[&mode=duplex|stream|unary][&params=<URL 编码的 JSON>][&thread=<句柄>][&deliver=<字幕流 ID>]   打开并拥有一个会话（mode 缺省 duplex）
GET /v1/ws?attach=<会话 ID>                                                                         只读旁听一个已有会话
```

另有 `&token=`（见 [auth.md](auth.md)）、`&vox_protocol=`。文本消息是 JSON 帧，二进制消息是二进制帧；服务端先发 `session`，客户端发 `end` 表示输入结束。音频订阅满了丢最旧的（约 1 秒），文本 / 控制订阅跟不上会被以关闭码 1013 `slow consumer` 踢掉。拥有者断开会取消会话；旁听者断开只是退订。打开会话失败时以 1008 关闭，原因里是错误文本。

```js
const ws = new WebSocket(`ws://127.0.0.1:8080/v1/ws?profile=echo&vox_protocol=0.1&token=${process.env.VOX_TOKEN}`);
ws.onopen = () => ws.send(JSON.stringify({ kind: "text", text: "hi" }));
ws.onmessage = (e) => console.log(e.data); // session → text "hi" → turn_end
setTimeout(() => ws.close(), 500);
```

## WebRTC（`rtcgw`）

```
POST /v1/rtc/offer?profile=<名字>      请求体 / 响应体都是 {"type":"offer|answer","sdp":"…"}
```

一个 HTTP 来回（等 ICE 收集完才回 answer，不做 trickle），响应头 `X-Vox-Session`。会话固定是 Duplex，目前不能带 `params`。音频是 Opus 48 kHz，网关在边界转成 profile 要的 PCM16；控制和文本走客户端创建的 DataChannel，消息是 JSON 帧（第一条是 `session`）。没编进 libopus 的构建里，带音频的 offer 回 501。完整的客户端写法看 `cmd/voxprobe` 的 `rtc` 子命令。

## 参考客户端

`cmd/voxprobe` 是按本协议写的冒烟客户端，每个请求都带 `X-Vox-Protocol`：

```sh
go run ./cmd/voxprobe ws    # WebSocket 拥有者 + 旁听者，打印服务端协议版本
go run ./cmd/voxprobe rtc   # WebRTC 音频 + DataChannel
```
