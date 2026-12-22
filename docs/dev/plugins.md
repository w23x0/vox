# 本机插件

插件可以只声明选项由 Vox 画，也可以[自带页面](#自带页面)装进 Vox 窗口，或者完全在外部显示。Go 程序通过 [desktop.Core](../../app/desktop/desktop.go) 管理独立进程和本机视图。插件只能向宿主声明来源和需求，彼此没有发现或调用接口。可参考[字幕便笺](../../app/plugins/notebook)、[VRChat 聊天框](../../app/plugins/osc)和[协作连接](../../app/plugins/link)。

## 安装和信任范围

**普通用户从 GitHub 仓库的 Release 安装插件，不需要上架目录，也不 clone 默认分支。** 仓库可以是任意公开 GitHub 仓库，例如 `owner/repo` 或 `https://github.com/owner/repo`。Vox 通过 GitHub API 读取这个仓库的发布列表（`pluginReleases`），用户选定 tag 后调用 `installPluginRelease` 下载对应发布产物：

- 发布附件是 `.zip`，文件名按 `-`、`_`、`.` 分词后要同时带当前系统和架构，例如 `my-plugin-linux-amd64.zip`；别名 `darwin`/`macos`、`amd64`/`x86_64`、`arm64`/`aarch64` 也认。平台不匹配或同时有多个匹配包时拒绝安装。
- 包内必须是根目录下的平铺普通文件（至少含 `plugin.json`），不能有子目录、符号链接或重名文件，文件数、大小上限与下面的安装规则一致。
- 下载时核对 GitHub Release 给附件提供的 `sha256:` 摘要，或同一次发布里的 `SHA256SUMS` / `checksums.txt` / `checksums` / `sha256.txt` 校验文件；两者都没有就拒绝安装。文件大小也要与发布记录一致。
- 安装成功后记录来源仓库、tag、提交（能查到就记）和附件摘要（`PluginState.source`）。更新由用户再次选择 Release 触发：同一仓库的新版本会保留原有设置，补上新设置的默认值，不自动追 HEAD 或默认分支。
- 每个插件占一个标识；从别的仓库或本地目录装同标识插件会要求先移除。`plugin.json` 的 `version` 仍是插件协议版本，Release tag 是插件发布版本，不要把两者混用。

把包含 `plugin.json` 的本机目录绝对路径交给 `installPlugin` 只是**开发时从本地目录加载**，不作为普通用户的安装入口。只复制清单、可选的入口程序和各页声明的文件，都要是目录根部的普通文件。清单上限 64 KiB，程序上限 256 MiB，页面文件用 UTF-8，每个最多 2 MiB，共计最多 4 MiB。文件名使用英文字母或数字开头，后续允许字母、数字、点、下划线、连字符，最多 80 个字符。带旧版 `width`、`height` 或 `overlay` 字段的清单会被拒绝，Vox 现在不开独立窗口和悬浮层，需要时由插件进程自己开。

安装后默认停用。启用状态、普通设置和暂停状态会保存。内容授权和会话在重启后失效。改变进程插件的设置会重启进程。重启后 10 秒内又提出同一端口、同一 `target` 的需求时，Vox 接回用户原来选的来源；换了 `target` 或带 `negotiation` 的需求要由用户重新选，页面读取授权也要重新给。

**只启用可信插件。** 启用就表示信任它：它可以直接用你配置的模型（会产生费用）、麦克风、热键、剪贴板和通知，不再逐项授权。停用插件会停掉它正在用的麦克风、热键和模型调用。可执行程序以当前系统用户身份运行，可以访问该用户的文件和网络，脚本需要系统有相应的解释器。Vox 不通过接口提供模型密钥。设置以明文保存并回显，只填普通选项或私有凭证路径。暂停控制的是 Vox 交给外发去向的内容。已经交付的数据、游戏自身的语音和插件独立发出的网络请求不受它控制。

### 调用 Vox 的功能

插件发 `{"op":"call","call":编号,"method":方法名,"value":参数}`，Vox 回 `{"op":"result","call":编号,"value":结果}` 或 `error`。清单里不用声明。方法名或参数不对时直接报错，不悄悄忽略。

| 功能 | 方法 |
| --- | --- |
| 模型 | `model.list`、`model.open`、`model.send`、`model.end`、`model.cancel`，见[按名字调用模型](#按名字调用模型) |
| 文字输出 | `output.copy`、`output.paste` 把 `text` 送剪贴板或当前窗口，返回 `summary` 和 `warning`，不告诉插件用了哪个工具 |
| 通知 | `notify.show` 发桌面通知；窗口打开时宿主不会重复弹 |
| 麦克风 | `microphone.list` 列输入设备；`microphone.start`（`device`、`rate`）由宿主录音并推 `{"op":"audio","id":"microphone","value":base64PCM}`；`microphone.stop` 停止，已录到的声音全部推完才回结果 |
| 全局热键 | `hotkey.subscribe`（`action`、`description`）声明本插件的一个动作；`hotkey.status`、`hotkey.enable`、`hotkey.configure` 查询、启用（桌面弹选键窗口）或改键。事件用 `{"op":"hotkey","id":动作名,"pressed":bool}` 推来。动作按插件标识隔离，多个插件可各自启用；一个插件进程只订阅一个动作，停用插件会撤销它的按键绑定 |

[`dictate`](../../app/plugins/dictate) 是用到全部这些功能的例子。

### 按名字调用模型

插件只写模型名，Vox 找到配了它的渠道、带上密钥去调用。插件看不到渠道和密钥。几个渠道有同名模型时，用排在最前面、能用的那个；没有就报错，不换成别的模型。文本、识别、翻译都是同一套：

```json
{"op":"call","call":1,"method":"model.open","id":"rec-1","value":{"model":"qwen-audio-3.1-asr-flash","mode":"unary","params":{"source_language":"zh"}}}
{"op":"call","call":2,"method":"model.send","id":"rec-1","value":{"kind":"audio","data":"base64 的 PCM16"}}
{"op":"call","call":3,"method":"model.end","id":"rec-1","value":null}
```

- `id` 由插件起，同时进行的调用不能重名，最多 16 个。`mode` 是 `unary`（一次给全部结果）、`stream`（边出边给）或 `duplex`（边送边出）。`params` 是这次调用的参数，识别和翻译的参数名见 [ability.go](../../contract/ability.go)。
- `model.open` 返回 `spec`，写明模型要的声音格式等。`model.list` 列出配置过的模型，每项有 `model`、`title`、`spec`，用不了的带 `unavailable` 原因。
- `model.send` 的 `value` 是一帧，格式同[自家网关](protocol.md)的 JSON 帧：声音和图片用 `data`，文字用 `text`。按发送顺序处理，处理完才回 `result`。积压超过 64 条会报错，请等前面的结果回来再送。
- 输出用 `{"op":"model","id":"rec-1","value":帧}` 推来。最后一定有一条 `{"op":"modelEnd","id":"rec-1"}`，失败时带 `error`，服务商报错另带分类 `code`（如 `auth`、`rate_limit`）。`model.cancel` 提前结束，之后也会收到 `modelEnd`。

## 从 Go 宿主调用

不写 Go 也可以用常驻程序 [`voxd`](../../app/cmd/voxd/main.go)。它把下表的方法原样开放给命令行，例如 `voxd call enablePlugin '{"id":"vox.osc","enabled":true}'`。

用 `desktop.New(desktop.Options{})` 创建核心，注册 `OnEvent` 后调用 `Start`，退出时调用 `Close`。`Start` 会探测全局热键服务并启动已启用的插件。`Core.Call(method, params)` 接受方法名和 JSON 参数。完整调用示例见 [TestEmbeddedPluginSnapshots](../../app/desktop/plugin_views_test.go)。

| 方法 | 参数及行为 |
| --- | --- |
| `installPlugin` | `{"path":"/绝对路径/插件目录"}`，开发时从本地目录安装 |
| `pluginReleases` | `{"repo":"owner/repo"}`，列出该 GitHub 仓库的发布版本和附件 |
| `installPluginRelease` | `{"repo":"owner/repo","tag":"v1.2.0"}`；`tag` 可省略用 latest，按当前平台校验并安装或更新 |
| `configurePlugin` | `id` 和 `settings`，按清单提供完整的字符串设置 |
| `enablePlugin`、`removePlugin` | 都要求 `id`，启停时另传 `enabled` |
| `workspace` | 获取 `Workspace`。后续 `workspace` 事件提供插件状态、视图版本、流及订阅，正文单独读取 |
| `setRoute` | 给插件的一项需求选来源。`id` 是插件标识，`port` 和 `revision` 取自当前订阅的 `port.id` 和 `revision`，`source` 是 `microphone`、`program:程序标识`（见 `programs`）或 `stream:流编号`，空串停止。见[选来源和翻译](#选来源和翻译) |
| `routeData` | `id` 和 `port`，读取正在交给这项需求的内容，格式同 `viewData` 的一项 `streams`。字幕给出最近六条，其他类型只有说明，还没有内容时为 null |
| `programs` | 列出正在出声的程序 |
| `setPersonalLanguage` | 传 `{"language":"zh"}` 设置个人目标语种，空字符串清除。读取 `workspace.personalLanguage` 查看当前设置 |
| `pauseSending` | `{"paused":true}` 暂停对外发送，传 false 恢复 |
| `viewBundle` | 传入本次的 `id`、`instance`、`view`，读取该页的文件内容 |
| `viewData` | 参数同上，读取该视图的快照 |
| `viewSource` | 在这三个字段外传 `stream` 和 `enabled`，授权或撤销本机读取 |
| `viewEvent` | 在这三个字段外传 `value`，只把事件交给视图所属的进程 |

### 按个人目标语种请求结果

个人目标语种由宿主保存在本机，与插件自己的语言设置无关。希望按用户选择显示字幕时，插件在未固定语种的输出端口上显式请求使用该设置。

```json
{"op":"subscribe","id":"reader","stream":71,"usePersonalLanguage":true,"target":"本机阅读"}
```

- `usePersonalLanguage` 只能用于订阅，不能再指定 `language` 或使用已限定语种的端口。原有固定语种、未指定语种的请求行为不变。该选项需要新版宿主。
- 未设置时，需求仍可见，选来源时会提示先设置。改动偏好会刷新还没选来源的请求的 `language` 和 `revision`。请从工作区重新读取版本。单独设置语种不会开始翻译、连接服务器或发送内容。
- 已授权（含等待协商确认）的需求保持获准的语种，撤回后再按当前偏好选择。

### 选来源和翻译

插件在 `subscribe` 里说明自己要哪类内容，需要翻译时用哪个模型。用户只选来源。

```json
{"op":"subscribe","id":"reader","language":"en","model":"qwen3.8-livetranslate-flash-realtime","target":"本机阅读"}
```

- 来源本身就是插件要的类型和语种时原样交付，不调用模型。没有语种信息的内容不能满足指定了语种的需求。
- 来源是声音，而插件要 `captions` 或 `voice` 时，用 `model` 翻成 `language`。译文和译音不互相顶替。没写 `model`、模型没配置或翻不了时，选来源会报错说明原因，不换别的模型。没有指定 `language` 且去向只有本人可见时，用个人目标语种。
- 模型名通常来自插件的 `model` 设置，让用户从支持的模型里选。费用算在用户自己的渠道上。
- 麦克风和程序声音由 Vox 按需打开，没有去向在用就自动关掉，不依赖窗口开着。程序的原声只在本机翻译，不交给插件，也不出现在来源列表里。
- 同一路声音、同一个模型和语种的多项需求共用一次调用，最后一项离开才停。读取现成译文的订阅不维持调用。
- 当前状态在 `workspace` 的请求里：`source` 是用户选的来源，`input` 是来源的流编号，`stream` 是实际交付的流编号，`model` 是正在用的翻译模型（空表示原样交付），`translate` 是插件写明的翻译模型，`problem` 是出错原因。

插件可以把需求限定在自己打开的一路输入上。下面先打开一路声音，再请求它的英文字幕，此处的 71 只在本进程内有效。插件不能点名别的插件，也不能替用户选来源。

```json
{"op":"open","id":"sound","stream":71,"rate":16000}
{"op":"subscribe","id":"reader","stream":71,"language":"en","model":"qwen3.8-livetranslate-flash-realtime"}
```

重新发送同一 `id` 的 `subscribe` 会撤回旧的选择，用 `unsubscribe` 取消需求。限定了输入的订阅随该输入关闭而取消，重新打开同名输入要重新订阅。渠道或密钥改动后，已经在用的翻译会继续，之后新选的来源用新配置。完整示例见[真实插件进程测试](../../app/desktop/plugin_demand_integration_test.go)。

### 数据视图

`views` 只描述可读取的数据，每个插件最多 12 个。没有 `entry` 时可以只声明视图，视图要么自带页面，要么列出可接收的类型。下面的清单可用于本机读取文字及字幕。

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

没有 `html` 的视图由 Vox 窗口画出插件提交的 `value` 和各路快照，来源由用户逐路接入或移除。

## 自带页面

给视图加上 `html`，它就成为 Vox 窗口里的一页，布局和交互由插件决定。页面大小随窗口变化，请让布局适应。`css` 和 `script` 可省略。

```json
{"id":"board","name":"看板","html":"board.html","css":"board.css","script":"board.js","accepts":["text","image"]}
```

`html` 是正文片段，脚本在正文之后执行。前端依赖请预先打包进这三个文件，图片可用 data URL。可参考[字幕便笺](../../app/plugins/notebook)、[协作连接](../../app/plugins/link)和 [dictate 页面](../../app/plugins/dictate/dictate.html)。视图声明了 `accepts` 时，由用户在 Vox 窗口里逐路接入或移除来源，插件不能替用户确认。

| 接口 | 用途 |
| --- | --- |
| `window.vox.onUpdate(listener)` | 得到当前快照和之后的每次更新，返回取消监听的函数。内容同 `viewData` |
| `window.vox.send(value)` | 把一个 JSON 值发给自己的进程，编码后最多 64 KiB。进程收到 `event` |
| `window.vox.interactive` | 有没有进程能接收 `send`。没有时调用 `send` 会抛错 |
| `window.vox.mode` | 现在总是 `inline`，表示装在 Vox 窗口里 |

- 页面装在沙盒里，和 Vox 窗口、其他插件页面都不同源，不在同一个进程。没有网络、本机文件、浏览器存储、剪贴板和麦克风，要这些请交给自己的进程。表单的默认提交会被拦下，请自己处理回车，并留意输入法的 `isComposing`。
- 页面关掉或切走就卸载，状态要留在进程里。窗口关掉后进程继续运行，再打开时从 `onUpdate` 拿到最新状态。
- 页面里没有处理的错误会显示在页面上方。

### 外观变量

Vox 在页面上提供下面的 CSS 变量，深浅色切换时实时更新，`<html>` 上同时有或没有 `dark` 类。用它们就能和 Vox 协调，也可以完全不用，自己的样式总能盖过 Vox 给的默认值。

| 变量 | 内容 |
| --- | --- |
| `--vox-background`、`--vox-foreground` | 页面底色和正文 |
| `--vox-card`、`--vox-card-foreground` | 浮起的一块 |
| `--vox-muted`、`--vox-muted-foreground` | 弱化的底色和说明文字 |
| `--vox-accent`、`--vox-accent-foreground` | 悬停和选中 |
| `--vox-primary`、`--vox-primary-foreground` | 主按钮 |
| `--vox-border`、`--vox-input`、`--vox-ring` | 边线、输入框边线、焦点框 |
| `--vox-danger`、`--vox-danger-foreground` | 危险操作的底色和错误文字 |
| `--vox-success`、`--vox-warning`、`--vox-info` | 状态文字 |
| `--vox-live` | 只表示“我正在发声” |
| `--vox-radius`、`--vox-font-sans`、`--vox-font-mono` | 圆角和字体 |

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
- 可选 `settings` 是一组含 `id`、`label`、可选 `default` 和 `hint` 的字符串选项。`kind` 写 `language` 时由 Vox 画成语言选择，值是语种代码。写 `model` 时用 `models` 列出插件支持的模型名，第一个是缺省，用户在 Vox 里从中选一个，例如 `{"id":"model","label":"识别模型","kind":"model","models":["qwen-audio-3.1-asr-flash"]}`。不填就用不了的选项写 `"required":true`，没填时插件不会启动，用户点开始时 Vox 当场要。可按需添加 `views`。没有 `entry` 时只能使用数据视图，不能声明进程输入输出端口。

## 消息

进程通过标准输入输出交换 UTF-8 JSON 行。Vox 启动进程后先发 `{"op":"start","settings":{...},"paused":true}`。空设置、false 和其他零值字段可能省略。插件在 8 秒内回复 `{"op":"ready"}`。每行都要刷新输出缓冲，单行上限 2 MiB。stdout 只放协议消息。停用时进程会被终止。

以下操作从插件发往 Vox。

| 操作 | 含义 |
| --- | --- |
| `open` | 使用已声明的输入 `id` 和本进程单调递增的正整数 `stream` 打开来源。可填写 `session`、`track`、`source`、`speaker`、`utterance`、`language` 和已有耗时 `elapsed`。声音需由清单或消息指定 `rate` |
| `data` | 按 `id`、`stream` 提交 `value`。同一输入重新打开后，旧编号的数据会丢弃 |
| `close` | 结束该 `id` 和 `stream`，同时撤回依赖它的去向与本机处理 |
| `subscribe` | 声明输出 `id`、可选 `language`、需要翻译时用的 `model` 和实际可知的接收者 `target`。可用 `stream` 限定本进程已打开的输入。声音输出可用 `rate` 指定采样率。再次声明撤销旧授权 |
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

1. 先由用户用 `setRoute` 选择来源。这时 `workspace` 中该订阅的 `pending` 为真，`input` 已选定，`stream` 仍为 0。这份需求暂不启动模型，也不接收正文。
2. 插件收到 `candidates`，用 [plugin.Candidates](../../app/plugin/protocol.go) 解析 `value`。其中 `input` 是匿名别名，`info` 和 `elapsed` 分别是输入格式和已有耗时。来源要先在本机翻译时，`options` 有一项，给出它的 `id` 和以往实测的 `elapsed`，只能交付译文。没有选项时按原样交付。
3. 使用 Vox 节点服务时，把解码后的候选原样传给 `Endpoint.OfferCandidates`。`Exchange.Match` 返回通道和本次选中的别名。按[协商流程](collaboration.md#多人信息流)确认路径，收到并核实 `Ready` 后才能发 `activate`。回传 `candidates` 中的订阅 `id` 和 `revision`，`choice` 填获选别名。原样交付时返回的是输入别名。举例假设本次版本是 42，获选别名是 `c861fe57`。

```json
{"op":"activate","id":"out-1","revision":42,"choice":"c861fe57"}
```

宿主只接受一次确认，授权失效后不再执行。输入关闭、撤销或换订阅会作废待确认的版本。收到 `end` 时即使尚无 `stream` 也要停止这次协商。别名仅用于核对本次路径，不能作为授权。新增接收者需使用新的订阅编号，同一份共享上行可沿用 `negotiation` 核对来源和处理。其他会话、连接或来源要使用新标识。

## 连接自建服务

按[多人协作](collaboration.md#多人信息流)签发每台机器的 `session`、`flow` 凭证。若要用桌面字幕，签发相同的 `-kind captions -lang en`，接收端不需要模型密钥。每台机器把自己的 `.flow` 文件放进单独的目录，凭证和身份文件权限设为 600。

新版 `vox.link` 使用协商订阅，需要同时更新宿主和插件。未使用 `negotiation` 的现有插件沿用原有调用方式。在 `app` 目录中准备独立进程的安装目录。字幕便笺和 VRChat 聊天框需要 Python 3，可直接使用各自的源码目录。

```sh
./build.sh    # 从当前源码重编 voxd 和全部插件到 bin/
```

1. 安装 `bin/plugins/link`，设置 `url`、`identity`、`session`、`flows` 和 `rate`。身份路径留空时沿用本机 Vox 身份。
2. 启用 `vox.link`。向 `connection` 视图发送 `"connect"` 事件，发布方先连，接收方随后连接。若发布方上线较晚，接收方可发 `"retry"`。用 `viewData` 读取当前连接状态，断开时发 `"disconnect"`。
3. 发布方核对订阅的类型、语种、目标和额度来源后，用 `setRoute` 选择本机来源。先完成这一步，接收方才会出现可供绑定的流。插件支持字幕中继和使用服务方额度的代译。受限的用户临时额度可通过[命令行](collaboration.md#使用用户临时授权)使用。
4. 接收方可以通过 `viewSource` 授权读取字幕，或用 `setRoute` 交给本机插件。切换接收端不会重复调用模型。

同一目录内只有来源、授权受众、信息、模型和费用归属一致的通道才作为同一需求的候选。文件名不决定通道。若同一需求匹配多组不同授权，插件拒绝该需求。同一范围内的通道 ID 对应多张不同凭证时，需要明确保留一张。命令行始终只使用 `-token-file` 指定的凭证。

`connection` 视图的 `transfers` 中，`audience` 是获准名单，`ready` 是实际就绪的接收者。增加接收者时，按新名单和新的订阅编号重新授权。正在使用的本机处理会暂时保留，等待期间暂停该路发送。此时 `workspace` 可能同时列出原订阅和新请求，按新请求的目标、编号和版本操作。只有同一来源、同一处理和同一通道才能加入共享。旧端口的内容不会转给新接收者，也不会补发。最后一名原接收者在新名单获准前离开时，剩余请求可重新选择来源。向该视图发送 `{"stop":"flow-3"}` 可以停止该路，另传 `receiver` 可以只撤回指定接收者。编号以当前视图返回的 `id` 为准。

每项传输的 `failures` 记录尚未解决的问题。发布端的 `receiver` 指向具体接收成员，`reason` 给出本机可确认的原因。重试成功只清除对应问题，`message` 保留第一条未解决的提示。断开重连会重新开始记录。

`routes` 按实际就绪的接收者给出 `reason`、输入已有耗时 `input`、处理耗时 `processing`、各段传输耗时 `transport` 和合计 `total`。每项时间里的 `Duration` 单位是纳秒。`Basis` 为 `measured` 表示实测，`estimated` 表示估算，空值表示未知。麦克风从采集起点计时，来历不明的已有内容不按零耗时处理。

等待选择和确认超过 30 秒会结束本次需求。双方已确认时，静默与暂停不会因首帧迟到而结束协商。上行在有实际内容可发时才接入。需求超时或授权失效后，接收方可向原连接发送 `"retry"` 重新申请。整个连接断开后需先 `"connect"`。发布方重新选择，旧的订阅编号、输入授权和队列不会转移到新请求。
