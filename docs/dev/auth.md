# 鉴权

本机网关只有两道关：**一枚令牌**（挡本机别的程序顺手花你的模型额度）和 **Origin 白名单**（挡浏览器里的任意网页）。代码在 `gateway/auth.go`。除 `GET /healthz` 外，所有路由（兼容接口和自家协议）都要令牌。

## 令牌文件

- 位置：`-token-file` 指定；缺省 `$XDG_CONFIG_HOME/vox/token`，即 `~/.config/vox/token`。
- 不存在时首次启动生成：32 字节随机数的十六进制，目录 0700、文件 0600。两个实例同时首次启动只有一个能建成。
- 文件对组或其他用户可读时**拒绝启动**（`chmod 600` 即可），文件为空也拒绝。
- 日志只打印路径，不打印令牌。
- 换令牌：删掉文件重启。

```sh
export VOX_TOKEN=$(cat ~/.config/vox/token)
```

## 怎么带令牌

| 写法 | 适用 |
|---|---|
| `Authorization: Bearer <令牌>` | 全部路由。OpenAI SDK 的 `api_key` 就是这么发的。 |
| `x-api-key: <令牌>` | 全部路由。Anthropic SDK 的默认写法。 |
| `?token=<令牌>` | 只有 `/v1/ws`（浏览器 WebSocket API 设不了请求头）。令牌会进访问日志和浏览器历史，能用请求头就别用它。 |
| 子协议 `openai-insecure-api-key.<令牌>`（同时带 `realtime`） | 只有 `/v1/realtime`、`/v1/realtime/translations`。OpenAI 在浏览器里的写法，openai-node 浏览器版就这么连。服务端只回选 `realtime`，不回显令牌。 |

令牌错或缺：兼容接口回各自格式的 401（OpenAI `code: invalid_api_key`；Anthropic `authentication_error`），自家协议回 `{"error":"missing or invalid token"}`，都带 `WWW-Authenticate: Bearer realm="vox"`。

```sh
curl -s localhost:8080/v1/profiles -H "Authorization: Bearer $VOX_TOKEN"
curl -s localhost:8080/v1/profiles -H "x-api-key: $VOX_TOKEN"
```

浏览器里连 Realtime（Node 22 自带的 `WebSocket` 也能直接跑）：

```js
const ws = new WebSocket("ws://127.0.0.1:8080/v1/realtime?model=echo",
  ["realtime", "openai-insecure-api-key." + process.env.VOX_TOKEN]);
ws.onmessage = (e) => { console.log(ws.protocol, JSON.parse(e.data).type); ws.close(); }; // realtime session.created
```

## Origin 白名单

浏览器会自动带 `Origin`，网页伪造不了；非浏览器客户端不带，只看令牌。

- 带 `Origin` 的请求必须精确命中白名单（`scheme://host[:port]`，大小写不敏感，结尾斜杠忽略，不支持通配），否则 403 `origin not allowed`。
- 例外：网关自己发的页面——`Origin` 等于 `http://` + 请求的 `Host`，且 `Host` 是字面回环地址（`127.0.0.1`、`[::1]`、`localhost`）时放过这一关，令牌照样要。只认字面回环地址是为了挡 DNS 重绑定。
- 默认白名单：`https://discord.com`、`https://ptb.discord.com`、`https://canary.discord.com`（Vencord 插件跑在 Discord 网页里）。`-allow-origin <origin>` 可重复追加。
- 命中后回 `Access-Control-Allow-Origin: <origin>`，并暴露 `X-Vox-Protocol`、`X-Vox-Session` 两个响应头。
- 预检（`OPTIONS` + `Access-Control-Request-Method`）在令牌检查**之前**应答：允许 `GET, POST, DELETE, OPTIONS` 和请求头 `Authorization, Content-Type, X-Vox-Protocol`；Chromium 要求的 `Access-Control-Allow-Private-Network` 也会回。所以**浏览器里只能用 `Authorization` 带令牌**（`x-api-key`、`X-Vox-Tenant` 不在允许列表里）。
- WebSocket 升级（`/v1/ws`、`/v1/realtime*`）另外按同一份白名单检查 Origin（同源也放行）。

```sh
./bin/vox -allow-origin http://localhost:5173
```

## 租户

令牌只回答「能不能用这个实例」，不决定租户。租户由 `X-Vox-Tenant` 头选，缺省是 `-tenant`（默认 `local`）；指向不存在的租户回 401。多租户配置见 [README.md](README.md#配置)。目前各租户没有各自的令牌。

## 别的机器：机器身份 + 凭证

别的 Vox 节点连本机走节点入口 `/v1/node`，不用本机令牌（令牌只给本机程序），鉴权在节点协议里：对方出示本机签给它的凭证，并证明自己就是凭证绑定的那台机器。凭证过期、被撤销、绑定的不是它都会被拒；撤销对进行中的连接也生效（一秒内断开）。机器身份和凭证的格式见 `stream` 包，节点协议见 `node` 包。

权限位的数值固定。2 是 `talk`（两端通话），8 是 `signal`（牵线），16 是 `caption`（指定收发方的译文字幕），32 是 `translate`（指定模型和额度的原声代译），64 是 `plan`（协商），128 是 `flow`（收发指定信息）。1 和 4 是保留位，带保留位的老凭证照常解析，不再授予相应权限。

- **内核命令行**：`vox -node` 开 `/v1/node`（和其余入口同一个端口）。签发 / 撤销：`vox token issue -rights talk -holder <对方 vox id> …`、`vox token revoke <凭证>`。

明文 WebSocket 没有通道绑定，跨机连接请使用 TLS。WebRTC 点对点另有通道绑定。

`plan`、`caption`、`translate` 分开签发并绑定机器。服务端对这三类凭证以及牵线凭证按签发的到期时间停止使用。详见[多人协作与翻译服务](collaboration.md)。

多人协议用 `session` 签发带会话与可协商成员名单的 `plan` 权限，和原双端协商的范围不同，不能混用。`flow` 凭证分别绑定发布者和每个接收者，指定来源、通道、信息类型和语言。代译时上行还需 `translate` 权限、模型和费用归属。每张凭证的范围最多 32 项，成员名单和受众均占用此限额。

## 译文字幕中继

同一台中继服务器 S 上，A 发给 B 的字幕由会话名、目标语言、A 和 B 的机器 ID 共同限定。S 分别给两端签发绑定机器且已封口的凭证。同服的其他设备即使知道会话名也无法订阅。A 在本机调用自己配置的模型，S 只转发译文快照，能看到内容，不在日志中记录正文。跨机部署时在前面配置 TLS，客户端使用 `wss://`。`vox captions` 和 `vox translate` 只对回环地址接受 `ws://`。

以下命令用三个独立身份在回环地址上验证。先运行 `go build -o vox ./cmd/vox`，在同一个临时工作目录下操作，命令中的 `./vox` 指向编译出的程序。

```sh
umask 077
A=$(./vox id -identity a/identity)
B=$(./vox id -identity b/identity)
./vox token issue -identity s/identity -rights caption -session game-1 -lang en -holder "$A" -to "$B" >send.token
./vox token issue -identity s/identity -rights caption -session game-1 -lang en -holder "$B" -from "$A" >receive.token
./vox -relay -identity s/identity -token-file s/local.token -addr 127.0.0.1:8787
```

另开终端让 B 先订阅，等到 stderr 显示「已订阅译文字幕」。

```sh
./vox captions -identity b/identity -token-file receive.token -url ws://127.0.0.1:8787/v1/node
```

在第三个终端由 A 发出已有译文。收发格式均为每行一个 `contract.Caption`，同一 ID 的定稿覆盖预览。接收端离线时发送方会收到错误，服务器不积压、不补发。

```sh
./vox captions -identity a/identity -token-file send.token -url ws://127.0.0.1:8787/v1/node <<'EOF'
{"role":"target","id":"1","ref":"s1","text":"See","final":false}
{"role":"target","id":"1","ref":"s1","text":"See you.","final":true}
EOF
```

输入结束后两端退出。要在传输中撤销 B 的权限，在 S 执行 `./vox token revoke -identity s/identity -token-file receive.token`。运行中的服务每半秒检查一次名单，到期也会断开。中继默认关闭，`-relay` 可独立于 `-node`、`-signal` 使用。

Go 客户端用 `captiongw.Open` 连接。发送端可在本机模型启动前创建独立的 `session.Subscribe(queue.Reliable, 64, contract.KindText)`，启动后调用 `link.Forward(ctx, sub)`。它只向中继发送译文，保留语句 ID 和原文引用。结束时调用 `link.End`，两端用 `link.Recv` 读到 `io.EOF` 或错误，并调用 `link.Close`。接收方以 `link.Route()` 中的 From 识别发送端，字幕里的 speaker 只供显示。

## 节点之间说话（talk）

两个互相允许的节点，起点（B）说话、终点（A）看字。A 签给 B 一张 talk 凭证（`vox token issue -rights talk -holder <B 的 vox id>`），B 凭它连 A 的 `/v1/node`（或经常开节点牵线），走节点协议的 `talk`，实现在 `gateway/peergw`。会话开始时在两条路线中选一次。起点调时，B 调用模型并把字幕发给 A。终点调时，B 把语音交给 A，由 A 调用模型，结果留在 A。A 替 B 调时用 B 签的短期令牌（起点付费，A 每次连厂商前要一张新的）。B 给不了令牌时，只有 A 明确允许（`-peer-own <profile>`）才用 A 自己的模型。B 的长期密钥不离开 B。

- A：`vox -node -peer-lang zh [-peer-token] [-peer-own <profile>]`。不给 `-peer-token` / `-peer-own` 时只收 B 调好的字幕（只允许起点调）。
- B：`vox speak -url ws://A:8787/v1/node -token-file a.token -profile <模型> [-source en] [-in voice.pcm] [-force self|peer]`。决定中会列出估算依据和排除原因。

`peergw.SpeakOptions.Latency` 可分别提供语音和字幕通道的单向耗时，也可提供起点调与终点调的完整首条译文和定稿样本。完整样本优先。缺少数据时按两机往返的一半估算传输，用模型就绪时间粗估首条，定稿时间保留未知。只有两条路线都可用且缺少足够样本时才需要额外探测。`talk` 的临时令牌机制用于原有双端协议。协作服务只开放[受限代译](collaboration.md#使用用户临时授权)中明确支持的授权方式。

只用 echo 和本机回环验证过，没跨真机、没调真模型。
