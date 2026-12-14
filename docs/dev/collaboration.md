# 双人翻译与协作服务

A 说话，B 要英文字幕。游戏照常传原声。B 拿得到游戏语音时，可以直接用 `captiongw.TranslateLocal` 和自己的模型处理，无需注册、连接 Vox 服务器或在 A 安装软件。要由 A 提供字幕或把原声交给指定服务端 S，才需要两端都参与。

## 在本机验收

在仓库根目录执行下面的测试。它们只使用临时身份、回环网络和模拟厂商，不需要麦克风或厂商密钥。

```sh
go test -race -count=1 ./routing ./node ./gateway/peergw ./gateway/captiongw ./cmd/vox
```

[分进程测试](../../cmd/vox/collaboration_test.go)实际启动服务端、发送端和接收端，验证收到同一句的预览与定稿、使用服务方或用户额度代译时只调用一次、只中继时不调用模型、服务器日志不含正文和凭证。[协商测试](../../gateway/captiongw/plan_test.go)还覆盖听者独立翻译、用户临时授权和断线撤权。[直连测试](../../gateway/captiongw/direct_test.go)只用回环网卡，不能据此推断公网穿透成功率。

## 配置服务端

四项能力分别启用，默认都关闭。节点身份和授权由部署方管理。只需要其中一项时，只开放对应的入口。

| 服务端参数 | 专用凭证 | 可做的事 |
| --- | --- | --- |
| `-plan` | `plan` | 双方交换本次语言需求、来源和通道能力，确认同一条路线 |
| `-signal` | `signal` | 交换 WebRTC 建连信息。直连后另验数据权限 |
| `-relay` | `caption` | A 提交已有译文，S 只向获准的 B 转发 |
| `-translate-config 文件` | A 用 `translate`，B 用 `caption` | S 接收原声，调用指定模型，把译文直接交给 B |

启用 `-plan` 后，S 只接受双方已确认的那条上行及对应凭证。单开 `-relay` 或代译时，可以按预先签发的数据权限直接连接，仍需 B 先订阅。只开代译时，A 不能提交现成字幕。B 的订阅不授予发送权限。详见[单开字幕中继](auth.md#译文字幕中继)。

服务端及模型厂商可以看到途经它们的内容。跨机连接请在服务端前配置 TLS，客户端用 `wss://`。命令行的 `ws://` 仅供本机回环测试。使用 Go 接口时，由接入者提供保密的底层连接。节点签名验证对端身份，不能为明文链路保密。

### 服务方额度

以下为接真实厂商时的配置，用到真实模型可能计费。只做验收请使用上面的测试命令。S 的 `translate.json` 可写成

```json
{
  "profiles": {
    "live": {
      "driver": "dashscope",
      "config": {
        "model": "qwen3.8-livetranslate-flash-realtime",
        "api_key_env": "VOX_TRANSLATION_KEY"
      }
    }
  },
  "policy": {
    "service": ["live"],
    "max_concurrent": 4,
    "max_session_seconds": 600,
    "max_calls_per_token": 5,
    "max_audio_seconds_per_token": 900
  }
}
```

由部署者在 S 的进程环境提供密钥。代译使用独立引擎与租户，`service` 只允许明确列出的单个翻译模型。所有上限都要设为正数。并发和连接时长从接入开始限制，调用次数和音频用量从首帧有效音频开始计算。后两项按凭证跨连接累计，只保存在进程内，重启清零。厂商返回的用量另行记录。未回报用量无法推断费用。

A 和 B 分别执行 `./vox id`，只把输出的机器 ID 提供给 S。下面命令在 S 执行，环境变量 `A`、`B` 分别存放这两个 ID。凭证签发和服务启动使用 S 的同一份身份。把每个文件只交给对应持有者，私钥留在各自机器上。

```sh
umask 077
./vox token issue -rights plan -session game-1 -holder "$A" -to "$B" >a.plan
./vox token issue -rights plan -session game-1 -holder "$B" -from "$A" >b.plan
./vox token issue -rights translate -session game-1 -lang en -holder "$A" -to "$B" -model live -pay service >a.translate
./vox token issue -rights caption -session game-1 -lang en -holder "$B" -from "$A" >b.caption
./vox -addr 127.0.0.1:8787 -plan -translate-config translate.json
```

先在 B 订阅，再在 A 发送。将 `URL` 设为服务端的 `wss://主机/v1/node`，本机回环可用 `ws://127.0.0.1:8787/v1/node`。B 按自己的订阅语种提出需求。A 的输入文件为不带 WAV 头的单声道 16 kHz 小端 PCM16。服务端按每条代译连接至多建立一次模型会话，B 从标准输出逐行读取 JSON 字幕。

```sh
# B
./vox captions -url "$URL" -token-file b.caption -plan-file b.plan
# A
./vox translate -url "$URL" -token-file a.translate -plan-file a.plan -track mic1 -model live -pay service -send-voice <voice.pcm
```

要改成 A 已有译文、S 只转发，用 `-plan -relay` 启动 S，给 A 签发[字幕发送凭证](auth.md#译文字幕中继)。B 的命令不变。A 用 `./vox captions -url "$URL" -token-file a.caption -plan-file a.plan -track mic1` 从标准输入逐行读译文快照。

### 使用用户临时授权

当前仅接入 Gemini Live 翻译的单次、锁模型临时令牌。只按文档和本地模拟服务验证过，尚未确认真实厂商是否按预期执行限制。其他驱动的一般临时 API Key 不自动具备代译资格。

要只开放用户额度，去掉上述 `profiles` 和 `policy.service`，保留四项上限，在 `policy` 内加入以下字段。

```json
{
  "delegated": {
    "live": {
      "driver": "gemini",
      "model": "gemini-4-live-translate",
      "endpoint": "https://generativelanguage.googleapis.com",
      "api_version": "v1beta"
    }
  }
}
```

S 将 A 的凭证签为 `-pay delegated`。A 的命令也改为 `-pay delegated` 并追加 `-config 本机租户配置.json -tenant local -profile 本机模型名`。本机模型的厂商、地址、版本和型号必须匹配。A 在验证 S 后向厂商申请令牌，线上只发送临时令牌和启动期限。S 只连部署者配置的地址。令牌由厂商核验，开始会话的期限和会话本身的最长时长分开计算。申请失败、凭证不符或额度耗尽都会停止，不会切换付款方。

## 接入 Go 客户端

- 独立翻译时，将游戏提供的音频副本交给 `captiongw.TranslateLocal`。用 `LocalModel.Supports` 检查语言和音频格式。插件只接收和呈现被分配给自己的信息。
- 协作时，B 先按需要打开字幕订阅。双方各自调用 `captiongw.Negotiate`。B 传入 `Participant.Need`，A 用 `Participant.Offer` 按目标语种返回获准提供的内容。用户未授权的模型或传输方式应在此处关闭。可用 `Participant.Accept` 在执行前再次核对提案。通过 `Proposal.Decision()` 查看候选、时间和排除原因。
- 直连先建立并验证通道，成功后才声明 `Direct`。失败时撤掉相应能力，重新比较仍获授权的通道。没有中继授权时，牵线服务不会自动承接数据。
- 双方各调用一次 `Agreement.Run`，并在退出时 `Close`。只给获选的执行方提供原声。A 已有目标译文时用 `Existing`，保留原句 ID。B 在 `Display` 回调内分发快照，切换显示位置不重新调用模型。手动驱动数据连接时，两端读完后分别调用 `Finish`，异常退出时调用 `Close`。
- 断开或撤权后，检查 `context.Cause(agreement.Context())`，关闭失效连接。正常完成时，协商连接的结束原因是 `io.EOF`。下一段使用新的协商结果或已获准的本机处理。库不会重放已发出的音频。游戏原声的生命周期始终由游戏控制。

`routing.Source` 使用会话、来源和音轨标识。说话人和原始发言标识在已知时填写。`SameUtterance` 要求原始发言标识存在且来源完全一致。只有混合音轨时保留它自己的来源，不能把两个模型偶然相同的字幕 ID 当作同一句话。

`routing.Choose` 先排除能力、权限、来源或方向不符的路径，再优先比较首条可读译文到达时间，相同再比较定稿。已知时间优先，全部未知时按可用顺序选择。游戏传输计入 `GameDelay`。同一时钟下有可靠原声时间时，按来源和语句 ID 分别用 `Timing.Observe` 记录 B 收到译文的耗时，近期样本填入 `Listener.Observed`。切换模型或网络后清除旧样本。不要直接相减两台机器的时钟。

完整样本优先于分段相加的估算。服务端只在内存中保留每个获准模型和额度来源最近一次成功会话的第一句耗时，十分钟后忽略。控制与数据走相同链路时可启用 `EstimateTransport`，用节点握手耗时的一半粗估缺失的服务端单向传输时间。没有依据的耗时保留未知。
