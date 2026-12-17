# 本机插件

Go 程序通过 [desktop.Core](../../app/desktop/desktop.go) 管理独立进程和本机数据视图。插件只能向宿主声明来源和需求，彼此没有发现或调用接口。可参考[字幕便笺](../../app/plugins/notebook)、[OSC 聊天框](../../app/plugins/osc)和[协作连接](../../app/plugins/link)。

## 安装和信任范围

把包含 `plugin.json` 的本机目录绝对路径交给 `installPlugin`。只复制清单和可选的入口程序，两者都要是目录根部的普通文件。清单上限 64 KiB，程序上限 256 MiB。文件名使用英文字母或数字开头，后续允许字母、数字、点、下划线、连字符，最多 80 个字符。带旧版 `html`、`css`、`script`、`width`、`height` 或 `overlay` 字段的清单会被拒绝。已安装的旧包需要更新清单并重新安装。

安装后默认停用。启用状态、普通设置和暂停状态会保存。内容授权和会话在重启后失效。改变进程插件的设置会重启进程并撤销旧授权。

**只启用可信插件。** 可执行程序以当前系统用户身份运行，可以访问该用户的文件和网络，脚本需要系统有相应的解释器。Vox 不通过接口提供模型密钥。设置以明文保存并回显，只填普通选项或私有凭证路径。暂停控制的是 Vox 交给外发去向的内容。已经交付的数据、游戏自身的语音和插件独立发出的网络请求不受它控制。

## 从 Go 宿主调用

用 `desktop.New(desktop.Options{})` 创建核心，注册 `OnEvent` 后调用 `Start`，退出时调用 `Close`。`Start` 会探测全局热键服务并启动已启用的插件。`Core.Call(method, params)` 接受方法名和 JSON 参数。完整调用示例见 [TestEmbeddedPluginSnapshots](../../app/desktop/plugin_views_test.go)。

| 方法 | 参数及行为 |
| --- | --- |
| `installPlugin` | `{"path":"/绝对路径/插件目录"}` |
| `configurePlugin` | `id` 和 `settings`，按清单提供完整的字符串设置 |
| `enablePlugin`、`removePlugin` | 都要求 `id`，启停时另传 `enabled` |
| `workspace` | 获取 `Workspace`。后续 `workspace` 事件提供插件状态、视图版本、流及订阅，正文单独读取 |
| `planOutput` | 使用和 `bindOutput` 相同的参数，`stream` 必须非零。只检查指定输入和能力，返回 [OutputPlan](../../app/desktop/output_plan.go) |
| `bindOutput` | `id` 是插件标识，`port` 和 `revision` 取自当前订阅的 `port.id` 和 `revision`。`stream` 填获准的本次输入流编号，填 0 撤销。允许加工时另传 `profiles` 或 `processors` |
| `setPersonalLanguage` | 传 `{"language":"zh"}` 设置个人目标语种，空字符串清除。读取 `workspace.personalLanguage` 查看当前设置 |
| `pauseSending` | `{"paused":true}` 暂停对外发送，传 false 恢复 |
| `viewData` | 传入本次的 `id`、`instance`、`view`，读取该视图的快照 |
| `viewSource` | 在这三个字段外传 `stream` 和 `enabled`，授权或撤销本机读取 |
| `viewEvent` | 在这三个字段外传 `value`，只把事件交给视图所属的进程 |

### 按个人目标语种请求结果

个人目标语种由宿主保存在本机，与语音输入的识别提示分开。希望按用户选择显示字幕时，插件在未固定语种的输出端口上显式请求使用该设置。

```json
{"op":"subscribe","id":"reader","stream":71,"usePersonalLanguage":true,"target":"本机阅读"}
```

- `usePersonalLanguage` 只能用于订阅，不能再指定 `language` 或使用已限定语种的端口。原有固定语种、未指定语种的请求行为不变。该选项需要新版宿主。
- 未设置时，需求仍可见，预检和授权会提示先设置。改动偏好会刷新尚未授权请求的 `language` 和 `revision`。请从工作区重新读取版本。单独设置语种不会开启处理、连接服务器或授权发送。
- 已授权（含等待协商确认）的需求保持获准的语种，撤回后再按当前偏好选择。宿主调用 `listen` 时也可用 `"usePersonalLanguage":true` 代替 `language`，返回的选项记录实际语种。

### 绑定前检查

宿主从 `workspace.processors` 取得注册的处理器及其输入输出格式，从 `listening` 取得本机翻译模型。检查某一份请求时，用它的当前版本、一个输入和准备授权的能力调用 `planOutput`。只读检查不会预留模型、进入协商、发送内容或改变请求版本。进程插件无权调用这个接口。

```go
// core 是本机 *desktop.Core，编号取自当前 workspace。
args := json.RawMessage(`{"id":"example.reader","port":"reader","revision":18,"stream":12,"profiles":["live"]}`)
value, err := core.Call("planOutput", args)
if err != nil {
    return err
}
plan := value.(desktop.OutputPlan)
if plan.Index < 0 {
    return errors.New(plan.Reason)
}
chosen := plan.Paths[plan.Index]
fmt.Println(plan.Reason, chosen.Timing, plan.NeedsNegotiation)
```

- `paths` 是本次本机选择考虑的路径，`index` 从 0 开始。空的 `steps` 表示原样交付。每一步列出处理器或模型、额度来源、输入输出格式和已有耗时。可复用已获准的完整处理时，`reuse` 为真，优先在可复用的处理里选择。
- 没有可用路径时，`index` 为 -1，查看 `reason`、各路径的 `excluded` 以及模型的 `unavailable`。例如订阅要求 16000 Hz，某条路径只能输出 48000 Hz，两项数值都会出现在排除说明里。指定了未知处理器、过期请求或不属于该请求的输入时，调用直接返回错误。
- `needsNegotiation` 为真时，本机选择还要参与协商。确认授权后另调 `bindOutput`，宿主按届时的输入、配置和需求重新核对。预检结果不能作为执行许可。

### 按订阅授权处理

插件用现有的 `subscribe` 提出需求。输出端口决定结果类型和去向范围。插件可以把需求限定在自己本次打开的一路输入上。下面的进程先声明一路声音，再请求英文字幕。清单需要预先声明输入端口 `sound` 和字幕输出端口 `reader`。

```json
{"op":"open","id":"sound","stream":71,"rate":16000}
{"op":"subscribe","id":"reader","stream":71,"language":"en","target":"本机阅读"}
```

此处的 71 只在该进程内有效。插件也可以省略订阅中的 `stream`，由宿主根据用户的操作选择输入。它无法点名另一个插件、选择模型或替用户授权。

Go 宿主从 `workspace` 取该订阅当前的 `revision` 和 `input`。没有指定输入时，从 `streams` 选择用户批准的那一路。假设宿主给上述输入分配的编号是 12，当前订阅版本是 18，下面是宿主传给 `Core.Call("bindOutput", …)` 的参数。

```json
{"id":"example.reader","port":"reader","revision":18,"stream":12,"profiles":["live"]}
```

- 省略 `profiles` 和 `processors` 时只准交付已有结果。没有匹配的内容就拒绝绑定。
- `profiles` 只授权其中列出的本机直连实时翻译模型，使用个人额度。输入采样率和目标语种必须受支持。只交付目标字幕，模型参数和凭证不交给插件。
- `processors` 指定 Go 宿主在 [`desktop.Options.Processors`](../../app/desktop/plugin_demand.go) 注册的处理能力。每项声明输入、输出、涉及声音时的采样率和 `Run`。宿主根据声明组合步骤。回调应响应上下文取消，交付后不再修改帧内容。注册能力本身不会启动处理。
- 订阅返回的 `input` 是宿主输入编号，`stream` 是实际交付的结果编号，`reason` 说明选路依据。绑定后 `path.steps` 记录实际执行的本机步骤，`path.timing` 给出从输入原始起点到当前结果的时间。每个本机步骤的首次有效输出、同句定稿会更新 `workspace`。实际处理尚未产生样本时保留未知。只向获准的去向交付结果，中间步骤不随之公开。处理意外结束时检查 `problem`。插件收到的 `deliver` 不带模型、配置或来源插件身份。

同一输入正在处理的结果只有本次授权仍然覆盖对应步骤时才能复用。模型重建后，尚未确认的旧候选失效。已有订阅可以继续，新订阅需重新授权，同名模型也使用新别名。首次输入到首个有效输出、同一句译文定稿的分段耗时可参与后续选择。样本仅在当前来源实例和配置下复用，在内存保留 10 分钟，至多 128 条。无法确定输入此前的耗时时，端到端时间仍为未知。

重新发送同一 `id` 的 `subscribe` 会撤回旧绑定。用 `unsubscribe` 取消需求，或由宿主用当前版本与 `stream: 0` 撤权。绑定本进程输入的订阅随该输入关闭而撤回，重新打开同名输入需重新订阅。最后一份处理需求结束会释放模型。读取已有结果的订阅不会延长计费。完整示例见[真实插件进程测试](../../app/desktop/plugin_demand_integration_test.go)和[处理器组合测试](../../app/desktop/plugin_demand_test.go)。

### 本机来源与处理

用 `collaborationMic` 的 `enabled` 控制协作麦克风。开启只在本机创建一路声音。停止会撤回该次采集关联的绑定，按键听写独立工作。

`listen` 要求在 `program` 和已选声音的 `stream` 编号中指定一项，并提供 `profile` 与目标语种（`language` 或 `usePersonalLanguage`）。需要播放译音时显式传 `playback: true`。当前只接受本机已配置的直连模型，已有声音的采样率必须与模型相符。

`listen` 返回的 `id` 标识本次请求，`output` 标识交付的流。相同输入实例、模型、额度、配置和输出要求可共用处理，分别取得请求编号。用 `listening` 和 `stopListening` 传 `{"id":12}` 查询或停止指定请求。只有一个请求时可以省略编号。最后一份处理请求结束后释放模型，读取已有结果的订阅不会延长计费。两个插件即使声明相同来源和音轨，也不会自动合并。

### 数据视图

`views` 只描述可读取的数据，每个插件最多 12 个。没有 `entry` 时可以只声明视图，必须列出可接收的类型。下面的清单可用于本机读取文字及字幕。

```json
{
  "version": 1,
  "id": "example.reader",
  "name": "本机接收端",
  "views": [{"id":"read","name":"记录","accepts":["text","captions"]}]
}
```

启用后从 `Workspace.Plugins` 找到对应插件，等 `ready` 为真，从 `views` 取当前的 `id`、`instance`、`view`。停用或重启后要重新获取。`accepts` 限制可选类型，每个视图最多逐路授权 32 路。撤销授权或结束来源后，下一份快照就移除该路。同名来源重新出现也要重新授权。

`viewData` 返回 `{revision, value, settings, streams}`。`value` 为进程最近一次通过 `view` 提交的 JSON，初始为 null。`streams` 按来源提供流编号、类型、说话人、语种等信息和 `samples`。样本带跨来源排序的 `order` 和下表所列的 `value`。字幕缓存本次流最近六条，修订沿用原顺序。其他类型只保留获准后最新一帧。要逐帧处理或接收完整事件序列，请使用进程端口。

## 带进程的插件

```json
{
  "version": 1,
  "id": "example.reader",
  "name": "本机阅读器",
  "entry": "reader",
  "outputs": [
    {"id":"view","kind":"captions","name":"我的阅读器","scope":"local"}
  ]
}
```

- `inputs` 是插件向 Vox 提供的来源。来自外部的内容标 `"received":true`，和本机取得的原始内容分开。
- `outputs` 是插件能显示或转发的去向。每个去向都要写明 `scope`。值为 `local` 时仅本人可见，`private` 发给明确的接收者，`public` 发到公共区域。
- 每个端口有 `id`、`name`、`kind`。可用 `language` 限定语种。语言用小写代码，如 `zh`、`en`。没有语言信息的输入不能满足指定语言的请求。声音端口可用 `rate` 固定 8000 到 192000 Hz 的整数采样率。实例省略时沿用声明，显式指定时必须一致。未固定的声音输入在 `open` 时必须指定采样率。
- 可选 `settings` 是一组含 `id`、`label`、可选 `default` 和 `hint` 的字符串选项。可按需添加 `views`。没有 `entry` 时只能使用数据视图，不能声明进程输入输出端口。

## 消息

进程通过标准输入输出交换 UTF-8 JSON 行。Vox 启动进程后先发 `{"op":"start","settings":{...},"paused":true}`。空设置、false 和其他零值字段可能省略。插件在 8 秒内回复 `{"op":"ready"}`。每行都要刷新输出缓冲，单行上限 2 MiB。stdout 只放协议消息。停用时进程会被终止。

以下操作从插件发往 Vox。

| 操作 | 含义 |
| --- | --- |
| `open` | 使用已声明的输入 `id` 和本进程单调递增的正整数 `stream` 打开来源。可填写 `session`、`track`、`source`、`speaker`、`utterance`、`language` 和已有耗时 `elapsed`。声音需由清单或消息指定 `rate` |
| `data` | 按 `id`、`stream` 提交 `value`。同一输入重新打开后，旧编号的数据会丢弃 |
| `close` | 结束该 `id` 和 `stream`，同时撤回依赖它的去向与本机处理 |
| `subscribe` | 声明输出 `id`、可选 `language` 和实际可知的接收者 `target`。可用 `stream` 限定本进程已打开的输入。声音输出可用 `rate` 指定采样率。再次声明撤销旧授权 |
| `activate` | 仅用于[需要协商的订阅](#需要协商的订阅)。回传本次的 `id`、`revision` 和获选的 `choice` |
| `unsubscribe` | 撤回该输出 `id` 的请求 |
| `status` | 用 `status` 提供简短运行状态 |
| `view` | 用 `id` 指定本插件声明的视图，`value` 是自定义的完整 JSON 状态 |

如果输入已有传输或处理耗时，可在 `open` 时提供 [routing.Timing](../../routing/timing.go)。以下输入来自外部，插件估计首条声音到达前已经过 35 ms，定稿时间未知。

```json
{"op":"open","id":"sound","stream":71,"rate":16000,"elapsed":{"First":{"Duration":35000000,"Basis":"estimated"}}}
```

`Duration` 单位为纳秒，`Basis` 为 `measured` 或 `estimated`，未知项目省略。负值、缺少依据的非零时间和早于首条的定稿会被拒绝。该记录只在本次输入实例内保留 10 分钟。确认整条输入属于某次原始发言时才填 `utterance`，不靠相同编号自动合并其他插件的输入。协作插件把接收端已核算的总值作为这一路输入的已有耗时，再次原样交付不会重复加上传输耗时。

一个端口可以同时用于多个来源或接收者。此时 `open`、`subscribe`、`unsubscribe` 用 `port` 引用清单里的端口名，`id` 区分各个实例。当前每个进程最多同时有 128 路输入和 128 项订阅。

Vox 通过 `deliver` 交付获准的结果，附带输出 `id`、Vox 编的 `stream`、语言或采样率及 `value`。显示端按 `stream`、角色和字幕 ID 更新原行。收到 `end` 时清空该路。暂停时 Vox 发 `pause`，其 `paused` 省略时表示恢复。暂停前尚未交付的外发队列及暂停期间的内容不会补发。本机显示仍可接收最新字幕。宿主调用 `viewEvent` 时，进程收到 `{"op":"event","id":"视图标识","value":...}`。`value` 最多 64 KiB，业务字段由插件自己定义。

| 信息类型 | `value` |
| --- | --- |
| `text` | UTF-8 文字 |
| `captions` | 完整字幕快照，含 `role`、`id`、`text`、`final`，可带 `speaker` 和 `ref`。预览与定稿沿用同一 ID |
| `voice` | 单声道小端 PCM16，按帧做 base64 编码 |
| `image` | PNG 字节的 base64 编码 |

例子中的阅读器在就绪后发出订阅请求。

```json
{"op":"subscribe","id":"view","language":"en"}
```

用户选定来源后，Vox 可能连续发来以下两行。第二行覆盖第一行。

```json
{"op":"deliver","id":"view","stream":12,"language":"en","value":{"role":"target","id":"7","text":"Good","final":false}}
{"op":"deliver","id":"view","stream":12,"language":"en","value":{"role":"target","id":"7","text":"Good morning","final":true}}
```

### 需要协商的订阅

普通订阅在宿主授权后直接交付。需要和其他节点共同选路的插件在 `subscribe` 中加 `negotiation`，填写本次协商的独立标识。下面以向一台设备发英文字幕为例。

```json
{"op":"subscribe","id":"out-1","port":"captions","language":"en","target":"设备 A","negotiation":"session-7"}
```

1. 先由宿主用 `bindOutput` 选择来源及允许的能力。这时 `workspace` 中该订阅的 `pending` 为真，`input` 已选定，`stream` 仍为 0。这份需求暂不启动模型，也不接收正文。
2. 插件收到 `candidates`，用 [plugin.Candidates](../../app/plugin/protocol.go) 解析 `value`。其中 `input` 是匿名别名，`info` 和 `elapsed` 分别是输入格式和已有耗时。每个 `options` 项提供一条已批准的完整本机转换的 `id` 和分段 `elapsed`。有选项时只能交付转换结果。没有选项时按原样交付。
3. 使用 Vox 节点服务时，把解码后的候选原样传给 `Endpoint.OfferCandidates`。`Exchange.Match` 返回通道和本次选中的别名。按[协商流程](collaboration.md#多人信息流)确认路径，收到并核实 `Ready` 后才能发 `activate`。回传 `candidates` 中的订阅 `id` 和 `revision`，`choice` 填获选别名。原样交付时返回的是输入别名。举例假设本次版本是 42，获选别名是 `c861fe57`。

```json
{"op":"activate","id":"out-1","revision":42,"choice":"c861fe57"}
```

宿主只接受一次确认，授权失效后不再执行。输入关闭、撤销或换订阅会作废待确认的版本。收到 `end` 时即使尚无 `stream` 也要停止这次协商。别名仅用于核对本次路径，不能作为授权。新增接收者需使用新的订阅编号，同一份共享上行可沿用 `negotiation` 核对来源和处理。其他会话、连接或来源要使用新标识。

接收方需要把同源副本纳入候选时，发出带 `localOnly: true` 和 `negotiation` 的 `subscribe`。必须提供 `session`、`source`、`track`，并带上已知的 `speaker` 和 `utterance`。宿主逐项核对用户选择的输入，不自动搜索其他插件。插件只收到候选别名、格式和耗时。选中本机路径后，插件发送 `activate`，宿主把结果放入本机工作区。发起协商的插件收不到正文和缓存。选中网络路径则用 `unsubscribe` 释放本机候选，收到内容后照常用 `open` 提供输入。

## 连接自建服务

按[多人协作](collaboration.md#多人信息流)签发每台机器的 `session`、`flow` 凭证。若要用桌面字幕，签发相同的 `-kind captions -lang en`，接收端不需要模型密钥。每台机器把自己的 `.flow` 文件放进单独的目录，凭证和身份文件权限设为 600。

新版 `vox.link` 使用协商订阅，需要同时更新宿主和插件。未使用 `negotiation` 的现有插件沿用原有调用方式。在 `app` 目录中准备独立进程的安装目录。字幕便笺和 OSC 聊天框需要 Python 3，可直接使用各自的源码目录。

```sh
mkdir -p bin/plugins/link
go build -o bin/plugins/link/voxlink ./plugins/link
cp plugins/link/plugin.json bin/plugins/link/
```

1. 安装 `bin/plugins/link`，设置 `url`、`identity`、`session`、`flows` 和 `rate`。身份路径留空时沿用本机 Vox 身份。
2. 启用 `vox.link`。向 `connection` 视图发送 `"connect"` 事件，发布方先连，接收方随后连接。两端和服务端均已升级且接收方有同源输入时，接收方可发送 `"connectWithLocal"`，将本机候选纳入本次连接的[持续流延迟比较](collaboration.md#多人信息流)。若发布方上线较晚，接收方可发 `"retry"`。用 `viewData` 读取当前连接状态，断开时发 `"disconnect"`。
3. 使用 `"connectWithLocal"` 时，接收方先在工作区找到 `localOnly` 请求，用 `bindOutput` 逐项授权同源输入和本机处理。某一项若只需要普通网络接收，在它还没提交本机候选时，可向 `connection` 视图发送 `{"receive":"flow-3"}`。编号取自该接收项当前的 `id`。仅该项撤回待选的本机订阅，按普通接收重新核对网络权限。其余项不变。停用、拒绝或缺少同源输入都不会自动触发网络接收。随后发布方核对请求的类型、语种、目标和额度来源，用 `bindOutput` 选择来源及允许使用的能力。接收端本机获选时，`connection` 的对应传输标有 `localOnly`。插件支持字幕中继和使用服务方额度的代译。受限的用户临时额度可通过[命令行](collaboration.md#使用用户临时授权)使用。
4. 接收方可以通过 `viewSource` 授权读取字幕，或通过 `bindOutput` 交给本机进程。切换接收端不会重复调用模型，断开服务也不会停止独立运行的本机抓音。

同一目录内只有来源、授权受众、信息、模型和费用归属一致的通道才作为同一需求的候选。文件名不决定通道。若同一需求匹配多组不同授权，插件拒绝该需求。同一范围内的通道 ID 对应多张不同凭证时，需要明确保留一张。命令行始终只使用 `-token-file` 指定的凭证。

`connection` 视图的 `transfers` 中，`audience` 是获准名单，`ready` 是实际就绪的接收者。增加接收者时，按新名单和新的订阅编号重新授权。正在使用的本机处理会暂时保留，等待期间暂停该路发送。此时 `workspace` 可能同时列出原订阅和新请求，按新请求的目标、编号和版本操作。只有同一来源、同一处理和同一通道才能加入共享。旧端口的内容不会转给新接收者，也不会补发。最后一名原接收者在新名单获准前离开时，剩余请求可重新选择来源。向该视图发送 `{"stop":"flow-3"}` 可以停止该路，另传 `receiver` 可以只撤回指定接收者。编号以当前视图返回的 `id` 为准。

每项传输的 `failures` 记录尚未解决的问题。发布端的 `receiver` 指向具体接收成员，`reason` 给出本机可确认的原因。重试成功只清除对应问题，`message` 保留第一条未解决的提示。断开重连会重新开始记录。

`routes` 按实际就绪的接收者给出 `reason`、输入已有耗时 `input`、处理耗时 `processing`、各段传输耗时 `transport` 和合计 `total`。每项时间里的 `Duration` 单位是纳秒。`Basis` 为 `measured` 表示实测，`estimated` 表示估算，空值表示未知。协作麦克风从采集起点计时，来历不明的已有内容不按零耗时处理。

等待选择和确认超过 30 秒会结束本次需求。双方已确认时，静默与暂停不会因首帧迟到而结束协商。上行在有实际内容可发时才接入。需求超时或授权失效后，接收方可向原连接发送 `"retry"` 重新申请。整个连接断开后要重新发送连接事件。发布方重新选择，旧的订阅编号、输入授权和队列不会转移到新请求。
