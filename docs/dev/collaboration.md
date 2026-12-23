# 多人协作

几台设备进同一个会话，互相要内容、给内容。代码在 [exchange](../../exchange)，字幕、文字、声音和图片都走这一套。只有三样东西：

| | 含义 |
| --- | --- |
| 有 `Have` | 我能给什么。语言留空表示要什么语言都行 |
| 要 `Want` | 我要谁的哪一路，什么类型、什么语言 |
| 路 `Road` | 经服务中转、两台设备直连，或中转时由服务的模型翻译。服务决定准许哪些，给的一方在准许的里面按耗时选 |

不用提前交换凭证文件。设备用服务认得的东西换一张会话凭证，每份内容的凭证在接通时当场签发，绑定设备和这一份内容。

服务和模型厂商看得到经过它们的内容。直连时对方看得到本机的网络地址。跨机请在服务前面配置 TLS，用 `wss://`；`ws://` 只能用于本机回环。

## 开一个服务

自带的服务只认一份名单，没有账号和邀请。每台设备运行 `vox id` 得到自己的编号，由管服务的人写进 `sessions.json`：

```json
{
  "game-1": {
    "members": {"<安的编号>": "安", "<鲍勃的编号>": "鲍勃"},
    "roads": ["relay", "direct"]
  }
}
```

```sh
go build -o bin/ ./cmd/vox
./bin/vox -addr 127.0.0.1:8787 -sessions sessions.json
```

启动日志里有 `server_id`。交给成员的服务地址是 `wss://主机/v1/node#<server_id>`，编号用来确认连到的就是这台服务。

- `roads` 不写就只中转。
- 改了名单马上生效：删掉的人立即断开。文件写坏时保留上一份，并在日志里报错。
- 不在名单里的设备来连时，日志会记下它的编号。

### 服务代译

在会话里加 `"translate": {"model": "live", "payment": "service"}`，指定了语言的字幕就由服务拿说话人的原声翻译，其他内容仍走 `roads`。模型和限额写在单独的文件里，用 `-translate-config translate.json` 打开：

```json
{
  "profiles": {
    "live": {
      "driver": "dashscope",
      "config": {"model": "qwen3.8-livetranslate-flash-realtime", "api_key_env": "VOX_TRANSLATION_KEY"}
    }
  },
  "policy": {
    "service": ["live"],
    "max_concurrent": 4,
    "max_session_seconds": 600,
    "max_calls_per_device": 5,
    "max_audio_seconds_per_device": 900
  }
}
```

接真实厂商会计费。上限都要设为正数。次数和音频时长按说话的设备累计，从第一次使用起每 24 小时一轮，只记在内存里，重启清零。几个人要同一份译文时只上传一次、只调一次模型。模型出错时直接停下，不换模型，也不重试。日志只记模型、付费方、时长、耗时和用量，不记内容。

### 使用用户临时授权

`payment` 写 `delegated` 时由说话的人付费：他的设备向厂商申请一枚短期令牌，服务拿它去调用，看不到长期密钥。现在只接了 Gemini Live 翻译，仅对照文档和本地模拟服务验证过，未真测。

`policy` 里去掉 `service`，加上：

```json
"delegated": {
  "live": {
    "driver": "gemini", "model": "gemini-4-live-translate",
    "endpoint": "https://generativelanguage.googleapis.com", "api_version": "v1beta"
  }
}
```

说话的一方本机模型的厂商、地址、版本和型号要和这里一致。申请失败或额度用完就停止，不会换成服务方付费。

## 连接

App 里用[协作连接](../../app/plugins/link)插件，填服务地址和会话名。命令行用 `vox flow`，给脚本和排查用：

```sh
AT='wss://主机/v1/node#编号'
# 收英文字幕，每行一个 contract.Caption
./bin/vox flow -at "$AT" -session game-1 -want captions -lang en
# 给出现成的字幕
./bin/vox flow -at "$AT" -session game-1 -give captions -lang en <captions.jsonl
# 服务代译：交出 16 kHz 单声道 PCM16 原声，由服务方付费
./bin/vox flow -at "$AT" -session game-1 -give captions -lang en -send-voice -pay service <voice.pcm
```

类型还可以是 `text`（每行一段）、`voice`（PCM16）和 `image`（一张 PNG）。交出原声必须写 `-send-voice`，付费方必须和服务的要求一致，不一致就不给。`-direct` 表示愿意直连，`-wait-for 2` 等两个人接好再开始，后来的人只收到之后的内容。

## 在 Go 里用

自己做服务时实现两个函数，账号、好友和邀请都在这里面，底座不知道它们：

| 服务实现 | 作用 |
| --- | --- |
| `Server.Enter` | 根据客户端交来的一段 JSON（登录结果、邀请、口令，最多 4 KiB）认人，返回会话、名字和期限。设备身份已经验过。限制尝试次数由服务负责 |
| `Server.Allow` | 某人要另一人的一份内容，给不给，准许走哪些路。在锁内调用，不能阻塞 |

把 `ServeEnter`、`ServeSession`、`ServeFlow` 接到 [nodegw.Server](../../gateway/nodegw/nodegw.go) 上。规则变了就调用 `exchange.Server.Recheck`，不再准许的立即停下；请走一个人用 `nodegw.Server` 的 `Admit` 和 `Recheck`。服务要翻译时用 [translator](../../exchange/translator)，要别的处理就实现 `Processor`。自带服务的 [sessions.go](../../cmd/vox/sessions.go) 是一个完整的例子。

客户端先 `Enter` 换凭证，再 `Join`，之后一直读 `Session.Recv`：

1. `Have` 说明自己能给什么。`Present` 和 `Left` 事件告诉大家谁在场、能给什么。
2. `Want` 要一份。对方收到 `Wanted`，用 `Give` 答应或 `Drop` 拒绝。`Wanted.Process` 非空时服务会先处理，答应之前要让用户知道用什么模型、谁付费。
3. 接通后双方收到 `Started`，一方用 `Out.Send` 写，另一方用 `In.Recv` 读，读到 `io.EOF` 表示给完。
4. 换语言就 `Drop` 旧的再 `Want` 一份，不用重连，别人不受影响。结束时双方收到 `Ended`，原因见 `Reason`。

几个人要同一份内容时拿到同一个 `Out`，写一次就行。给他们的来源不同时，`Source.Stream` 要起不同的名字。

## 验证到什么程度

```sh
go test ./exchange/... ./node ./gateway/nodegw ./cmd/vox
```

以上测试只用临时身份、本机网络和模拟厂商。[分进程测试](../../cmd/vox/collaboration_test.go)实际启动服务和一给两收三个客户端，走过中转、直连、服务方代译和用户付费代译。没有验证跨网络、NAT 穿透和真实厂商。
