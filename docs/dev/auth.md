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
    "profile":"dashscope/livetranslate"}}}}]}
```

`url` 是「接口」页列出的地址之一，`token` 是复制来的凭证，`profile` 是 App「模型」页里的模型名。直连是明文 WebSocket，没有通道绑定，跨不可信网络时防不了中间人。

**只量延迟的凭证**：凭证有一项 `probe` 权限，只能量到那个节点的往返，不能调模型。能调或能牵线的凭证都隐含它，所以手里有调用凭证的一方可以往下分一张给别的机器量延迟，不用回去找节点主人：

```sh
vox token delegate -rights probe -holder <对方 vox id> -ttl 1h "$(cat call-token)"   # 分一张，打印出来交给对方
vox ping -token vt1.… ws://中继:8080/v1/node                                          # 对方量往返
```

分出来的凭证只会更小（权限、范围、有效期都不能放宽），绑定的那台之外谁拿到都用不了；撤销上一层，分出去的跟着失效。

**送字的凭证**（「A 说的话到 B 看到的字」，见 ROADMAP 已拍板）：凭证有一项 `deliver` 权限，B 签给 A，A 的模型出的字就能推给 B。和调模型分开：允许你给我送字不等于允许你用我的模型。字由谁调模型就由谁推：

- A 本机调：A 直接连 B 推。
- A 借来的中继 R 调：A 把 B 的凭证往下分成「只能送字、绑定 R、12 小时」的一张，加上 A 签的来源证明（证明是 A 托付的，不是谁捡到凭证自己改绑的）交给 R，R 连 B 推。B 看到的是「A 的字，经 R 送来」，名单按 A 判断。R 找 B 的办法和 A 一样：B 有直连地址就直连；B 在路由器后面、挂在常开节点上时，A 再把自己在那个常开节点上的牵线凭证往下分成「只能牵线、只能连 B、绑定 R、12 小时」的一张一起交给 R，R 经同一个常开节点牵线、WebRTC 点对点连 B（握手照样绑 DTLS 指纹）。
- B 自己调：A 把声音交给 B（B 也借给了 A），字不走网，直接进 B 的收件。

委托到期 B 就断开推字连接，所以会话还在时 A 在委托剩一半有效期时重新往下分一张，经节点协议的 `redeliver` 交给调的那台：中继先用新委托连好 B 再收掉旧连接，B 自己调时把到期时间往后挪。往下分的不会比 B 签给 A 的原凭证长，原凭证到期就续不了。

替人推字的那台（`vox -node`、App 节点入口）按调用方限同时在跑的调用数、同时在推的收字方数和新开推字的速度，全机推字连接也有总数（`nodegw.DefaultLimits`）；超了回「对方太忙」，A 按普通失败选下一条路。

由谁调按整段延迟选（A 到调的那台 + 那台出第一个字 + 那台到 B），见 `engine/deliver.go`。命令行联调：

```sh
vox token issue -rights call,deliver -holder <A 的 vox id>     # B 上签，交给 A
vox -addr 0.0.0.0:8787 -node -inbox                              # B：收到的字打到标准输出
vox say -config a.json -profile r -deliver to.json "你好"          # A：to.json = [{"url":"ws://B:8787/v1/node","token":"vt1.…"}]
```

B 在路由器后面时，B 用 `-register` 挂到常开节点上，A 的 `to.json` 写牵线入口和常开节点签给 A 的牵线凭证（和 `node` driver 的配置一样）：`[{"rendezvous":"wss://常开节点/v1/node/signal","signal_token":"vt1.…","token":"vt1.…"}]`。

**牵线凭证的范围**：`signal` 凭证带范围（`-scope`）时，范围是能连的节点（机器 ID）：只能 connect 到范围里的节点，不能用来 register。A 给中继的那张就是这样往下分的，中继拿它连不了常开节点上的别的节点，也不能把自己挂上去。

桌面 App：B 在「接口」页名单上打开那台机器的「可以给我送字」（App 签的凭证都带着 `deliver`，开关管放不放行，关掉立即断开，不用重签；早先签的只有调用权限的凭证要「重新签发」）。A 在「模型」页把 B 加进「借别的电脑」（B 没有模型可借也能加，只用来送字），之后「让别人听懂我」面板的「送到」里多一行「B 的 Vox」，打开后字也推给 B，说话中途打开、关掉也立即生效（由谁调不变），每台送到没有显示在那一行（不论由哪台机器调，结果都报回 A）。B 收到的字显示在「听懂别人」和悬浮字幕里，前面标着是谁说的。

