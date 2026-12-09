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
| `?token=<令牌>` | 只有 `/v1/ws` 和桌面 App 的插件接口 `/v1/plugin/…`（浏览器 WebSocket API 设不了请求头）。令牌会进访问日志和浏览器历史，能用请求头就别用它。 |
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
- 例外：网关自己发的页面（桌面 App 的本机字幕页 `/captions`）——`Origin` 等于 `http://` + 请求的 `Host`，且 `Host` 是字面回环地址（`127.0.0.1`、`[::1]`、`localhost`）时放过这一关，令牌照样要。只认字面回环地址是为了挡 DNS 重绑定。
- 默认白名单：`https://discord.com`、`https://ptb.discord.com`、`https://canary.discord.com`（Vencord 插件跑在 Discord 网页里）。`-allow-origin <origin>` 可重复追加。
- 命中后回 `Access-Control-Allow-Origin: <origin>`，并暴露 `X-Vox-Protocol`、`X-Vox-Session` 两个响应头。
- 预检（`OPTIONS` + `Access-Control-Request-Method`）在令牌检查**之前**应答：允许 `GET, POST, DELETE, OPTIONS` 和请求头 `Authorization, Content-Type, X-Vox-Protocol`；Chromium 要求的 `Access-Control-Allow-Private-Network` 也会回。所以**浏览器里只能用 `Authorization` 带令牌**（`x-api-key`、`X-Vox-Tenant` 不在允许列表里）。
- WebSocket 升级（`/v1/ws`、`/v1/realtime*`）另外按同一份白名单检查 Origin（同源也放行）。

```sh
./bin/vox -allow-origin http://localhost:5173
```

## 租户

令牌只回答「能不能用这个实例」，不决定租户。租户由 `X-Vox-Tenant` 头选，缺省是 `-tenant`（默认 `local`）；指向不存在的租户回 401。多租户配置见 [README.md](README.md#配置)。每个租户各自的令牌等做中继时再说。

## 别的机器：机器身份 + 凭证

别的 Vox 节点调本机的模型走节点入口 `/v1/node`，不用本机令牌（令牌只给本机程序），鉴权在节点协议里：对方出示本机签给它的调用凭证，并证明自己就是凭证绑定的那台机器。凭证过期、被撤销、绑定的不是它都会被拒；撤销对进行中的会话也生效（一秒内断开）。机器身份和凭证的格式见 `stream` 包，节点协议见 `node` 包。

- **内核命令行**：`vox -node` 开 `/v1/node`（和其余入口同一个端口），持本机签的凭证就能调。签发 / 撤销：`vox token issue -holder <对方 vox id> …`、`vox token revoke <凭证>`。
- **桌面 App**：「接口」页的「让别的电脑借用」。节点入口是单独的端口（默认 8787，所有地址），默认关；本机接口照旧只听 127.0.0.1。放行要同时满足：凭证有效，且对方的机器身份**此刻**在名单里。把对方的机器身份加进名单时 App 签一张只有那台机器能用的凭证（90 天，「复制凭证」发给对方）；移出名单 = 撤销凭证 + 立即断开它的会话。App 和 `vox` 命令行共用机器身份（`~/.config/vox/identity`）和撤销名单（同目录的 `revoked`），在哪边撤销都算。

对方也用 App 时，在「模型」页「借别的电脑的模型」里填名字、地址（`IP:端口`）和凭证就行：App 连一次问清能借哪些模型（节点协议的 `list`），和本机同名的模型并成一条路线，由选路决定走哪边。被借的一方替别人调只用它自己的密钥和免费模型，不会再转给它借来的机器，对外也只列这些。用 `vox` 命令行时，用 `node` driver 把你当上游：

```json
{"tenants":[{"id":"local","profiles":{
  "borrowed":{"driver":"node","config":{
    "url":"ws://192.168.1.20:8787/v1/node",
    "token":"vt1.…",
    "profile":"dashscope/qwen3.8-livetranslate-flash-realtime"}}}}]}
```

`url` 是「接口」页列出的地址之一，`token` 是复制来的凭证，`profile` 是 App「模型」页里的模型名。直连是明文 WebSocket，没有通道绑定，跨不可信网络时防不了中间人。

## 熟人互相说话（talk）

两台互相允许的 Vox，一个人（B）说话、另一个人（A）看字。A 签给 B 一张 talk 凭证（`vox token issue -rights talk -holder <B 的 vox id>`），B 凭它连 A 的 `/v1/node`（或经常开节点牵线），走节点协议的 `talk`，实现在 `gateway/peergw`。会话开始时按实测延迟选一次走法：B 自己调、把字幕发给 A；或 B 把语音交给 A，由 A 调，结果留在 A。A 替 B 调时用 B 签的短期令牌（B 出钱，A 每次连厂商前要一张新的）；B 给不了令牌时，只有 A 明确允许（`-peer-own <profile>`）才用 A 自己的模型。B 的长期密钥不离开 B。

- A：`vox -node -peer-lang zh [-peer-token] [-peer-own <profile>]`。不给 `-peer-token` / `-peer-own` 时只收 B 自己调好的字幕。
- B：`vox speak -url ws://A:8787/v1/node -token-file a.token -profile <模型> [-source en] [-in voice.pcm] [-force self|peer]`。选的走法和依据（两边到服务商的延迟、两机往返）打在日志里。

只用 echo 和本机回环验证过，没跨真机、没调真模型。
