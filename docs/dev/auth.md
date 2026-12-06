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
