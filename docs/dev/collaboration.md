# 多人协作与翻译服务

一台机器在一个会话里可以同时提供和接收多路信息。每项需求有独立的来源、接收方和期望结果。双方只交换有关的声明，各自复算并确认路线。更换需求时撤销旧的 ID，再提出新需求。退出一条订阅不会停掉其余订阅。

## 多人信息流

服务端单开 `-plan` 只协商。开启 `-flow` 同时允许中继获准的流。两者都可以加 `-translate-config` 开放指定的模型处理。命令行用 `vox flow` 传送每行一份的 `contract.Frame` JSON，`Data` 用 base64 编码。类型可以是 `text`、`captions`、`voice`、`image`，分别用 UTF-8、字幕快照、PCM16、PNG。发声音还要显式加 `-send-voice`。

例如让 A 发送同一份文本给 B 和 C。三台机器各运行 `./vox id`，在服务端把机器 ID 分别存入 `A`、`B`、`C`。在服务端签发以下文件，每人只取自己的两份。跨机部署请配置 TLS，使用 `wss://`。

```sh
umask 077
./vox token issue -rights session -session meeting -holder "$A" -peers "$B,$C" >a.session
./vox token issue -rights flow -session meeting -track chat -kind text -channel up -holder "$A" -to "$B,$C" >a.flow
for role in b c; do
  if [ "$role" = b ]; then id="$B"; else id="$C"; fi
  ./vox token issue -rights session -session meeting -holder "$id" -peers "$A" >"$role.session"
  ./vox token issue -rights flow -session meeting -track chat -kind text -channel down -holder "$id" -from "$A" >"$role.flow"
done
./vox -addr 127.0.0.1:8787 -flow
```

将 `URL` 设为节点地址，本机可用 `ws://127.0.0.1:8787/v1/node`。先启动 A，等它加入会话后分别启动 B、C。默认第一位接收者确认后即开始，后加入者只接收新内容。这里让 A 等两位都准备好。

```sh
# A
printf '%s\n' '{"Kind":2,"Codec":"text","Data":"SGVsbG8="}' | ./vox flow -url "$URL" -session-file a.session -token-file a.flow -wait-for 2
# B
./vox flow -url "$URL" -session-file b.session -token-file b.flow
# C
./vox flow -url "$URL" -session-file c.session -token-file c.flow
```

要共享一次代译，三张数据凭证都改用 `-kind captions -lang en`，发布方凭证另加 `-model live -pay service`。按下文配置翻译服务后，A 用 `./vox translate -url "$URL" -session-file a.session -token-file a.flow -model live -pay service -send-voice -wait-for 2 <voice.pcm` 发送原声。B、C 仍用 `vox flow`。相同上行授权和处理步骤的订阅共用一次上传和调用，最后一个接收者离开会停止处理。

Go 接入用 [flowgw](../../gateway/flowgw)。`Join` 建立控制连接。接收方先用 `Open` 建立接收连接，再 `Request`。来源方收到 `Requested` 后 `Offer`。双方检查 `Proposed`，同意时 `Accept`，收到 `Ready` 才可执行。来源方对同一上行只开一条连接，`Shared` 表示已预留或正在共享。单独撤销用 `Cancel`。每个连接只用一个读者，结束时调用 `Close`。

使用服务端数据通道时，`Session.Endpoints` 接受本次明确选定的凭证。每个插件实例、服务和会话分别调用。接收方调用 `Endpoint.Request` 登记候选下行并提交一项需求。发布方用 `Endpoints.Match` 匹配 `Requested`，调用 `Endpoint.Offer` 提交相同范围内的上行。不同受众、模型或付款方同时匹配时，返回 `ErrAmbiguousPermit`。同一范围的通道 ID 也不能重复指向不同凭证。

持有宿主批准的[匿名候选](../../routing/local.go)时，发布方调用 `Endpoint.OfferCandidates(ctx, event, candidates, shared)`。首次提交时 `shared` 传空串。`Exchange.Match(event)` 核对提案并返回通道和选中别名。新增接收者时仍需取得新的授权，用 `OnChannel` 限定原通道，`shared` 填原别名。每个候选代表完整的本机处理，分段耗时不包含输入已有的耗时。只有确认 `Ready` 后才能让宿主执行。

直接管理本机输入和模型的程序可用 `Endpoint.OfferLocal(ctx, event, inputs, models)` 逐项声明。输入使用需求中的 `Source`，输入和模型的 `At` 填来源节点。模型使用本机的 `routing.Own` 额度和本次协商内的别名。凭证限定上行允许传出的信息。例如允许本机原声转字幕、只向服务传字幕时，上行仍然只能发送字幕。不要在声明里写配置名称、密钥或本地路径。

`Proposed` 事件的 `Path` 记录选中的输入和有序步骤，`SelectionReason` 和 `Timing` 是本端复算的理由与合计。`Exchange.Channel` 在发布方核对本机处理后的首段上行，在接收方核对末段下行。双方核对提案后调用 `Exchange.Accept`，收到 `Ready` 再用 `Exchange.Ready` 取得选中的发布凭证或接收连接。加入已有共享上行时可用 `Endpoint.OnChannel(id)` 限定已获选的同一通道，仍需为新接收者独立协商。用完关闭交付的连接和 `Exchange`。

同一次 `Proposal` 可以包括同一来源的已有结果和原始输入副本。若现成结果能原样交付，优先使用它，避免再次调用模型。若结果无法交付，才考虑本次已经获准的其他处理。例如发布者的译文无法转发时，接收者仍能用自己已有的原声副本和自己已批准的模型。这个选择不会自动改为上传原声。三方都要复算，涉及这种选择时请一起升级协商端和服务端，消息格式保持不变。

`Ended` 的 `Reason` 保留原始原因码。对于 `no_route`，本机核对提案并确认无路后，`SelectionReason` 会区分无法连成完整路径与已有候选全部被排除，并按声明顺序最多列出三类不同原因。查看逐项记录可用 `event.Proposal.Decision()`，在返回 `routing.ErrNoRoute` 时读取 `Paths[i].Excluded`。没有提案或没有经过核对时不要从远端文字推断具体原因。

流协商等待双方确认的期限为 30 秒。双方确认后可以等首帧到来再开上行。等待中保持控制连接和已登记的下行，授权到期、撤权或断线时释放。此时尚未启动服务端模型，首帧到来时仍须通过额度和模型检查。

正常结束时读完数据连接直到 EOF，即使控制连接先收到 `Ended` 也要读完。下行在提交需求时绑定具体连接。断线后同名新连接不能接替旧需求。重新选择时应释放旧的 `Exchange`，用新的 `Request` 发起协商。直接使用双方自己的传输时，双方处理完最后一帧后调用 `Session.Finish`。经 `flow` 传送的订阅由数据连接收尾。

## 名单和许可由服务当场决定

上面的凭证都要提前签好，名单、语言写死在里面。有自己服务的部署用 [flowgw.Host](../../gateway/flowgw/live.go)，成员只凭一张会话凭证进来，其余在连着的时候变。底座不知道账号、好友和邀请，只问服务结论。

| 服务实现 | 作用 |
| --- | --- |
| `Host.Enter` | 根据插件交来的一个 JSON 值（登录结果、邀请、口令，最多 4 KiB）认人，返回会话、显示名和期限。设备身份已经验过。限制尝试次数由服务负责 |
| `Host.Allow` | 某人想要另一人的一份内容，给不给，要不要由服务用指定模型处理。为 nil 时同一会话里都给。在锁内调用，不能阻塞 |

接法：`nodegw.Server.Enter = host.ServeEnter`，`flowgw.Server.Host = host`，`Host.Identity` 和节点入口用同一个。服务已有自己的登录接口时，可以不用 `Enter`，直接用 `Membership{Live: true}.Issue` 签好交给客户端。

客户端先用 `flowgw.Enter` 换凭证，再 `Join`。需要事先知道服务的机器 ID，防止连到冒充的。凭证到期前可以反复用，断线重连不用再过一次服务。

1. 来源方用 `Announce` 说明自己能给什么，语言留空表示要什么语言都行。`Present` 和 `Left` 事件告诉大家谁在场、能给什么。
2. 要内容的一方调用 `Ask`，收到 `Granted` 后用 `Event.Endpoint.Request` 正式提出。来源方收到的 `Requested` 也带着 `Endpoint`，用它 `Offer`。之后和上文的协商一样。几个人要同一份内容时共用一次上传。
3. 换语言时 `Cancel` 旧的，再 `Ask` 一份，不用重连，别人不受影响。
4. 服务改了规则后调用 `flowgw.Server.Recheck`，不再准许的立即停下。请走一个人用 `nodegw.Server` 的 `Admit` 和 `Recheck`。

同一会话的成员互相看得到。在场名单要能装进一条 16 KiB 的消息，装不下就不再接新人。完整例子见 [live_test.go](../../gateway/flowgw/live_test.go)，只在本机回环验证过。

## 定向字幕接口

A 说话，B 要英文字幕。游戏照常传原声。B 拿得到游戏语音时，可以直接用 `captiongw.TranslateLocal` 和自己的模型处理，无需注册、连接 Vox 服务器或在 A 安装软件。要由 A 提供字幕或把原声交给指定服务端 S，才需要两端都参与。

## 在本机验收

在仓库根目录执行下面的测试。它们只使用临时身份、回环网络和模拟厂商，不需要麦克风或厂商密钥。

```sh
go test -race -count=1 ./routing ./node ./gateway/peergw ./gateway/flowgw ./gateway/captiongw ./cmd/vox
```

[分进程测试](../../cmd/vox/collaboration_test.go)实际启动服务端、发送端和接收端，验证收到同一句的预览与定稿、使用服务方或用户额度代译时只调用一次、只中继时不调用模型、服务器日志不含正文和凭证。[协商测试](../../gateway/captiongw/plan_test.go)还覆盖听者独立翻译、用户临时授权和断线撤权。[并行通道测试](../../gateway/captiongw/channels_test.go)验证同一份译文经不同通道交付、单独撤权和按上行绑定模型。[直连测试](../../gateway/captiongw/direct_test.go)只用回环网卡，不能据此推断公网穿透成功率。

## 配置服务端

以下入口分别启用，默认都关闭。节点身份和授权由部署方管理。只需要其中一项时，只开放对应的入口。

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

在 Go 服务中，`captiongw.NewTranslator` 会绑定服务方列出的直连模型。成功替换租户配置后，原绑定停止接受新调用和新成员。已经打开的会话仍然使用原模型。新配置需要重新核准，并构造新的 `Translator`。每个实例独立累计额度，替换实例时请同时轮换发布凭证，避免旧凭证在新实例上重新取得额度。

发布端用 `TranslationLink.Wait(ctx)` 同时读取结束原因和厂商用量。超额或撤权时，如果连接仍可写，返回的错误也可能附带最终用量。一次共享调用只在发布端结算一次，接收端看不到用量。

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

## 按信息和通道选路

选路可以单独使用，无需连接协作服务器。用 `routing.Demand` 指定来源、接收节点和所需信息 `Want`。把本次可用的能力填入 [`routing.Network`](../../routing/network.go)。

| 字段 | 接入方提供的事实 |
| --- | --- |
| `Inputs` | 哪个节点已经有什么信息。用 `routing.Original` 标记原始起点。游戏已送到 B 的音频是另一份 `Input`，位置为 B，`Elapsed` 包含游戏的传输时间。 |
| `Channels` | 每条单向通道的 ID、起止节点、能传的类型 `Supports`、本次获准传的类型 `Allowed` 和耗时。反向传输需要单独声明。 |
| `Models` | 在哪个节点能将什么输入转换成什么输出，以及模型别名、可用性、授权、限额、付款方和处理耗时。只能接收指定通道的输入时填 `Via`。 |

`Info` 由信息类型和语种组成。传输改变所在节点，模型处理改变信息。调用 `network.Plan(demand, samples)` 就能组合并比较路径。用 `decision.Paths[decision.Index]` 取选中项，先检查错误。每项保留起始输入、依次经过的 `Hop` 和 `Model`、端到端耗时及排除原因。已知完整路径时也可以直接调用 `routing.Choose`。

同一位置上各份输入的 ID 要能区分。同一节点的入站通道也各有独立 ID。多条通道可以传同一种信息，分别参与选择。每条路径只经过同一位置的同一种信息一次。组合过多时返回 `ErrTooComplex`，调用方可缩小到本次协作涉及的能力。底座只做计算，执行范围由实际接入的协议和资源决定。

## 接入 Go 客户端

独立翻译时，将第三方应用提供的音频副本交给 `captiongw.TranslateLocal`。用 `LocalModel.Supports` 检查语种和音频格式。显示位置由本机决定，切换时继续分发同一份快照。

定向字幕使用 A、B 和一台服务 S 各自的节点身份。`captiongw.Negotiate` 和 `Planner.Serve` 把定向凭证接入 `flowgw` 的同一套需求、提案、确认和退出流程。B 可以先按语言请求，A 回应时补全唯一的同源音轨。普通会话仍要求提交完整来源。

原有字幕命令、Go 入口和定向凭证格式保留。旧版 `plan` 线上消息已移除，服务端和使用 `-plan-file` 的两端需要同时更新。仅协商的权限不能用来传输正文。

1. B 在 `captiongw.Need` 里填写语言、已取得的输入副本、获准的本机模型和可接收的通道。要从 S 收字幕时，先在 S 用接收凭证订阅。同一条 `Route` 在 S 上只有一个接收端。
2. 双方各自调用 `captiongw.Negotiate`。B 提供 `Participant.Need`，A 用 `Participant.Offer` 按目标语种返回 `Supply`。A 有现成译文时，`Offer.Input` 直接填目标字幕。定向字幕接口优先交付同源同语种字幕，无法交付时只考虑另行批准的处理。
3. 在 `Offer.Channels` 和 `Need.Channels` 分别列出本次同意发送、接收的端点。`Channel.Peer` 填对端机器 ID。A、B 之间的字幕通道先建立并认证，双方填同一通道 ID。发给 S 的每条上行由 `Supply.Tokens[通道ID]` 提供对应凭证。只有 S 核验通过的权限才出现在 `Service.Access` 中。原声上行只能使用该凭证指定的模型和额度。
4. `Participant.Accept` 可以查看 `Proposal.Decision()` 并否决提案。双方确认本次完整来源、声明和执行路径。通过 `Agreement.Path()` 取得选中步骤。双方各调用一次 `Agreement.Run`，退出时 `Close`。手动驱动数据连接时，两端读完后分别调用 `Finish`，异常退出时调用 `Close`。

在 `captiongw.Execution` 里按 ID 绑定资源，只需提供本端要用的部分。

| 字段 | 索引 | 用途 |
| --- | --- | --- |
| `Voices` / `Existing` | 输入 ID | 原声副本或已有字幕快照 |
| `Models` | 本机模型别名 | 仅在本机处理时使用的模型配置 |
| `Links` | 通道 ID | 已认证的端到端字幕连接或 B 在 S 上的订阅 |
| `Dial` | 上行通道 ID | 由 A 建立到 S 的数据连接 |
| `UserGrants` | 上行通道 ID | 仅在选择用户额度代译时用于申请受限令牌 |

B 用 `Display` 分发快照。未选中的连接仍归调用方管理。所选的资源缺失、断开或撤权后，检查 `context.Cause(agreement.Context())` 并关闭失效连接。正常完成时结束原因为 `io.EOF`。下一段按仍然可用的能力重新协商。库不会擅自换路、改变付款方或重放音频。游戏原声的生命周期始终由游戏控制。

## 关联来源和记录时间

`vox flow` 和 `vox translate` 的标准输入可能经过转发或加工，协商时保留未知的前段耗时。已知的传输和处理时间仍分别记录。通过 Go 接口提供确切原始输入时可用 `routing.Original`。JSON 耗时中指定了 `Basis` 为 `measured` 或 `estimated` 时，必须同时提供非空的 `Duration`（纳秒）。明确填 `0` 表示已知零。无法计时时省略该项。

`routing.Source` 记录会话、原始来源、音轨以及已知的说话人和发言标识。同源副本沿用同一份 `Source`，用不同的 `Input.ID` 和 `At` 标明取得方式和所在节点。`SameUtterance` 要求原始发言标识存在且来源完全一致。混合音轨保留自己的标识，两个模型偶然相同的字幕编号不能用来关联发言。

先排除来源、权限、方向和额度不符的路径，再比较首条可读结果和定稿时间。对每一项，优先采用同一路径的端到端样本。只有一项样本时，另一项保留时序相符的分段估算。

分段按实际步骤相加。例如原声到服务端需 25 ms，服务端收到输入到模型返回首条译文需 220 ms，译文送达需 30 ms，首条的端到端估算是 275 ms。模型就绪不算首条译文。缺失任一段时总值仍为未知。没有完整计时可用时，只在同一输入且缺失相同步骤的候选中比较剩余的首条耗时。没有可比依据时沿用声明顺序。

控制与数据通过同一网络连接同一服务时，可在提交需求或供给前调用 `Session.EstimateTransport()`。定向字幕用 `Participant.EstimateTransport`。估算值是发送 hello 到收到 welcome 的往返时间的一半，包含验签和接入处理。只补齐本端缺失的服务通道时间，保留已知值，直连与第三方通道不套用此值。

B 能用同一时钟确定原声起点时，按来源和语句 ID 分别用 `Timing.Observe` 记录首次可读快照和定稿。只需第一句时，每次调用使用一份零值 `routing.CaptionTiming`，将字幕和相对首帧的耗时传给 `Observe`。返回 true 表示取得首条可读译文或同一句的定稿，用 `Timing()` 读取。将近期样本填入 `Need.Observed[agreement.Choice()]`，用于下次协商。请先初始化 `routing.Samples`，只提供本次会话有关的记录。不要直接相减两台机器的时钟。

`Choice()` 等于 `Path.ID()`。它按来源流、具体输入、沿途通道及其方向、模型位置和别名、语种和额度来源区分计时，跨句沿用。同一路径的端到端样本优先于分段估算。切换显示位置不影响计时。更换模型或网络时应更换对应的别名或清除旧样本。时间记录不提供发言身份或执行权限。

S 从首帧合法原声开始，到模型给出首条可读译文和同句定稿分别计时，不含 A 到 S 和 S 到 B 的传输。每项在服务端交付成功后就能用于下一次协商。收到空白预览、原文或另一句定稿都不会改变样本。调用随后中断时，已交付的首条仍有效，缺失的定稿保持未知。

服务端在内存中按模型、额度来源和目标语种保留最近的样本，最多 128 条。自首条产生起十分钟过期，迟到的定稿不会续期或覆盖新调用。`TranslationUsage.Elapsed` 返回本次调用的处理耗时。服务日志只在对应样本已知时写入 `model_first` 和 `model_final`，不写入字幕、语句编号或凭证。
