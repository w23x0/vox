# 写插件（协议 0.1，试验）

外壳对接系统，插件对接软件（VRChat、Discord、OBS……）。插件和外壳之间就是信息流：插件把拿到的文字、声音交给外壳，外壳调模型后把结果（字幕）给回去；插件也可以接成某条流水线的输入或输出。插件接口挂在桌面 App 的本机接口上（`http://127.0.0.1:8080`），用同一个本机令牌（[auth.md](auth.md)）。**协议版本 `0.1`，不承诺稳定**，每个响应带 `X-Vox-Plugin-Protocol: 0.1`。代码在 `app/pluginapi`，例子是 `plugins/vrchat`。

两种插件：

- **独立运行**：一个可执行文件，Vox 负责安装、启动、停止、设置（设置页「插件」）。
- **寄生**：活在别的软件里（Discord 的 Vencord 插件、OBS 浏览器源），在那边装，自己连本机接口。

## 接口

| 路由 | 做什么 |
|---|---|
| `GET /v1/plugin` | `{"protocol":"0.1","stability":"experimental","reserved":["listen","speak","pairing"],"inputs":[…]}` |
| `GET /v1/plugin/captions`（WebSocket） | 订阅字幕和显示设置。`?stream=` 可重复，只收这几路（不带 = 全部）；`?name=` 是给用户看的名字，带了就算接在流水线上，主界面对应面板会列出「插件：名字」 |
| `POST /v1/plugin/captions` | 推字幕：一条快照或一个数组，要么全收要么全不收（204 / 400） |
| `GET /v1/plugin/input`（WebSocket） | 当流水线的声音输入，`?name=` 必填 |
| `GET /captions` | 本机字幕页（不要令牌，见下） |
| `/v1/plugin/pairing/…` | 配对插件向外壳要的能力（见「配对」） |

调模型直接用兼容接口（[compat.md](compat.md)）：文字 `/v1/chat/completions`；实时语音 `/v1/realtime`（含转写会话 `?intent=transcription`）、`/v1/realtime/translations`；整段转写 `/v1/audio/transcriptions`（上传 WAV）；合成语音 `/v1/audio/speech`；生图 `/v1/images/generations`。模型名用 `GET /v1/models` 列：列出全部模型，带 `description`（这个模型能做什么的中文说明）、`modes`、`input_kinds` / `output_kinds` 和 `live_translate` / `transcribe` 等能力，按需求挑。对话接口里的图片输入还不支持，会明确报错。

浏览器里的 WebSocket 设不了请求头，所以 `/v1/plugin/…` 也接受 `?token=`。

### 字幕：订阅

连上后先收到一条显示设置，再收到各路**还没说完**的句子，之后是实时的快照。已经说完的旧句子不补发，重连不会把说过的话再发一遍。

```json
{"type":"display","style":{…captionstyle…},"hidden":["speak"]}
{"type":"caption","t":5210,"stream":"speak","id":"item_b","role":"target","ref":"item_a","text":"Hello","final":true}
```

- `caption` 就是 [captionfeed v1](captionfeed.md) 的快照加一个 `type`。`t` 是外壳启动以来的毫秒数。同一 `stream` + `id` + `role` 后一条覆盖前一条。
- `display` 是所有显示出口共用的样式（悬浮窗、本机字幕页画的都是它），`hidden` 是外壳当前不显示的路（悬浮字幕没勾「我说的也显示」时是 `speak`）。要画字幕的插件照它过滤；只转发文字的插件（VRChat）可以不管。
- 外壳自己的路：`listen` = 程序声音那条流水线，`speak` = 麦克风那条，`pairing` = 配对节点对本机说的话（带 `speaker`）。
- 跟不上（缓冲满）会被断开（关闭码 1013），重连即可。

### 字幕：推送

把别处拿到的字幕（比如语音频道里谁在说）推到悬浮窗和本机字幕页上：

```sh
curl -s localhost:8080/v1/plugin/captions -H "Authorization: Bearer $VOX_TOKEN" \
  -d '{"stream":"discord","id":"u42-7","role":"target","text":"我们走左边","final":true,"speaker":"Alice"}'
```

- `stream` 自己起名，不能用 `listen` / `speak` / `pairing`（外壳的路只能订阅）；`id`、`role`（`source` / `target`）必填；`speaker` 可选，显示时做句首标签（没有说话人时标路名）。
- 不认识的字段、不认识的 `type` 都报 400，不会被悄悄忽略。
- 也可以在订阅连接上直接发 `{"type":"caption", …}`；发错会被断开（关闭码 1003，原因里写着哪里不对）。

### 声音输入

插件连上 `/v1/plugin/input?name=游戏语音` 后，`listen` 流水线的程序下拉框和 `speak` 流水线的麦克风下拉框里多出「插件：游戏语音」。选了它的流水线开始时外壳发：

```json
{"type":"start","codec":"pcm16","rate":16000,"channels":1}
```

之后插件按这个格式发二进制消息（16 位小端单声道 PCM，每条 20 ms 左右）。流水线停时外壳发 `{"type":"stop"}`；`start` 之前、`stop` 之后到的数据丢掉。插件断开时流水线显示「恢复中」，30 秒内同名重连回来会再收到 `start`。同名的第二个连接回 409。目前只有声音能当输入；插件当流水线的输出就是订阅那一路的字幕（声音输出还没有）。

## 独立插件

一个文件夹，根上放清单 `plugin.json`：

```json
{
  "id": "vrchat",
  "name": "VRChat 聊天框",
  "version": "0.1.0",
  "description": "一句话说明",
  "exec": "vox-vrchat",
  "settings": [
    { "key": "speak", "label": "发我说的话的译文", "type": "bool", "default": true },
    { "key": "port", "label": "OSC 端口", "type": "number", "default": 9000, "help": "设置项下面的一行说明" }
  ]
}
```

- `id`：小写字母、数字、连字符，也是安装后的文件夹名。`exec`：文件夹里的可执行文件。设置项类型只有 `string` / `number` / `bool`，外壳按它渲染成表单。清单里有不认识的字段会报错。
- 启动时的环境变量：`VOX_URL`（本机接口地址）、`VOX_TOKEN`（本机令牌）、`VOX_PLUGIN_ID`、`VOX_PLUGIN_SETTINGS`（合好默认值的设置，JSON 对象）。
- 设置改了外壳会重启插件。停止（含外壳正常退出）时先发 SIGINT，3 秒不退再强杀；外壳崩溃时 Linux 上插件会收到 SIGTERM（`Pdeathsig`）。
- 插件自己退出算崩溃：设置页显示退出码和最近 30 行输出（stdout 和 stderr 都收），不自动拉起，用户点「重新启动」。
- 本机接口可能没开或还没起来：连不上就隔几秒重试。

### 自带设置页

表单渲染不了的界面（配对码、配对列表这类）由插件自己做：清单里写 `"page": "/"`（以 `/` 开头的路径），外壳启动插件时多给两个环境变量：

- `VOX_PLUGIN_PAGE_ADDR`：外壳挑好的本机空闲地址（`127.0.0.1:端口`），插件在这里提供页面；
- `VOX_PLUGIN_PAGE_KEY`：这次启动的 key。

插件在跑时，设置页「插件」里内嵌显示 `http://<地址><page>#key=<key>`（也能在浏览器里打开）。key 在 `#` 后面，浏览器不会发给服务器，别的网页也读不到；页面里的脚本读出来，放在自己请求的 `Authorization: Bearer <key>` 头里，插件只认带对 key 的请求，再用 `VOX_TOKEN` 转给外壳。插件还应该只认 `Host` 是这个地址的请求（防 DNS 重绑定）。例子见 `plugins/pairing`。

安装：设置页「插件」里填文件夹的完整路径，或一个 `.zip` / `.tar.gz` 的地址（清单在压缩包根上，或在唯一的顶层文件夹里）。装进 `$XDG_DATA_HOME/vox/plugins/<id>/`（缺省 `~/.local/share/vox/plugins/`），同 id 的会被替换。随 App 附带的插件在 App 可执行文件旁边的 `plugins/` 里（`plugins/build.sh <目录>` 编），同 id 时用户装的优先。

最小的独立插件（Go，订阅 `speak` 流水线的定稿译文打印出来）：

```go
u := os.Getenv("VOX_URL") + "/v1/plugin/captions?name=打印&stream=speak&token=" + url.QueryEscape(os.Getenv("VOX_TOKEN"))
c, _, err := websocket.Dial(ctx, strings.Replace(u, "http", "ws", 1), nil) // github.com/coder/websocket
for err == nil {
	var m struct{ Type, Role, Text string; Final bool }
	var b []byte
	if _, b, err = c.Read(ctx); err == nil && json.Unmarshal(b, &m) == nil && m.Type == "caption" && m.Final && m.Role == "target" {
		fmt.Println(m.Text)
	}
}
```

完整的例子（重连、设置、退出时收尾）见 `plugins/vrchat/main.go`；带自带设置页的例子见 `plugins/pairing`。

## 配对（0.1 experimental）

配对插件（`plugins/pairing`）向外壳要的能力。机器身份、凭证、连接、短期令牌都在外壳里（`app/pairing`，见 [auth.md](auth.md#桌面-app配对)），这些端点只收发配对码、名单和开关，不给出任何凭证或密钥。成功都回最新状态（同 `GET`），失败回 400 和给人看的原因；不认识的字段报 400。

| 路由 | 做什么 |
|---|---|
| `GET /v1/plugin/pairing` | 状态：本机配对码、节点入口开没开、写进配对码的地址、配对列表（每个节点的允许开关、正在对本机说话的连接数、本机是不是正在对 TA 说话和走法） |
| `GET /v1/plugin/pairing/hold`（WebSocket） | 连着期间节点入口开着。插件在跑时一直连着，插件停了、崩了，连接一断入口就关、进来的连接断开 |
| `PUT /v1/plugin/pairing/config` | `{"port":8787,"public":"主机:端口","rendezvous":"wss://…/v1/node/signal","rendezvous_token":"…"}`：端口、公网地址、牵线节点和它的凭证（凭证只写；空 = 不改，`rendezvous` 置空时一起清掉） |
| `POST /v1/plugin/pairing/friends` | `{"code":"vox-pair1:…","name":"可选"}`：按对方配对码加入配对名单；已经在名单里就更新地址和凭证 |
| `PATCH /v1/plugin/pairing/friends/{id}` | `{"name":…,"allow_token":…,"allow_own":…}`：改名字和两个允许开关（用 TA 的令牌替 TA 调 / 用我的额度替 TA 调） |
| `DELETE /v1/plugin/pairing/friends/{id}` | 移出名单，立即断开 |
| `POST /v1/plugin/pairing/friends/{id}/talk` | 开始对 TA 说话 |
| `DELETE /v1/plugin/pairing/friends/{id}/talk` | 停止对 TA 说话 |

「对某人说话」是 `speak` 流水线的一个输出：流水线在跑就多加这一路；没在跑就只为配对节点开它（麦克风、模型、源语种用存的设置，不开虚拟麦克风和本机字幕）。流水线还开着本机要模型结果的输出（虚拟麦克风、本机字幕）时，配对节点这几路只能走「自己调」，把本机会话的字幕原样转过去（同一句话不调两次模型），字幕是这条流水线的目标语种；只给配对节点用时每一路按延迟自动选，译成对方要的语种。配对节点对本机说的话进字幕总线的 `pairing` 这一路（外壳自己的路，插件只能订阅），`speaker` 是对方的名字，句子 `id` 前面加了对方身份的前 8 位。

## 寄生插件

在宿主软件里直接连本机接口：

- **浏览器页面**（Vencord 插件跑在 Discord 网页里）：Origin 要在白名单里（默认放行 Discord 的三个域名，见 [auth.md](auth.md)），用 `new WebSocket("ws://127.0.0.1:8080/v1/plugin/captions?token=…")`，HTTP 请求用 `Authorization` 头。
- **OBS 浏览器源**：直接用本机字幕页 `http://127.0.0.1:8080/captions#token=<本机令牌>`。它和悬浮窗画同一份字幕、用同一份样式（「悬浮字幕」设置页里调），背景透明。令牌在 `#` 后面，不发给服务器。页面本身不要令牌；它连 `/v1/plugin/captions` 时 Origin 是本机网关自己，放行。

```js
const ws = new WebSocket(`ws://127.0.0.1:8080/v1/plugin/captions?stream=listen&token=${token}`);
ws.onmessage = (e) => { const m = JSON.parse(e.data); if (m.type === "caption" && m.final) console.log(m.text); };
```
