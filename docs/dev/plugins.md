# 桌面插件

插件可以只提供页面、只启动独立进程，或同时提供两者。用户在 Vox 中选择内容来源，插件之间没有发现或互相调用的接口。实际安装包可参考[悬浮字幕](../../app/plugins/subtitles)、[OSC 聊天框](../../app/plugins/osc)、[字幕便笺](../../app/plugins/notebook)和[协作连接](../../app/plugins/link)。

## 安装和信任范围

「插件」页可以安装含有 `plugin.json` 的本地文件夹。Vox 只复制清单、可选的入口和各页明确声明的资源。文件名使用英文字母或数字开头，后续允许字母、数字、点、下划线、连字符，最多 80 个字符。只收根目录的普通文件，不接受链接。清单上限 64 KiB，程序上限 256 MiB。页面文件用 UTF-8 编码，每个最多 2 MiB，共计最多 4 MiB。

安装后默认停用。启用状态和普通设置会保存，内容授权、正在显示的窗口和会话不会随重启恢复。纯页面修改设置后立即更新。带有进程的插件改设置会重新启动，旧页面和授权同时失效。

**只启用可信插件。** 可执行程序以当前系统用户身份运行，可以访问该用户的文件和网络，脚本需要系统有相应的解释器。Vox 不通过接口提供模型密钥。设置以明文保存并回显，只填普通选项或私有凭证路径。暂停控制的是 Vox 交给外发去向的内容。已经交付的数据、游戏自身的语音和插件独立发出的网络请求不受它控制。

## 自带界面的插件

每个页面都有自己的 HTML、样式、脚本和数据。可以在主界面内打开，也能独立打开。声明 `overlay` 的页面还可由用户选择悬浮显示。插件可以同时声明多个页面，最多 12 个。下方是只显示文字和图片的清单。

```json
{
  "version": 1,
  "id": "example.viewer",
  "name": "看板",
  "views": [{
    "id": "board", "name": "看板",
    "html": "board.html", "css": "board.css", "script": "board.js",
    "accepts": ["text", "image"], "width": 680, "height": 240,
    "overlay": true
  }]
}
```

`html` 是页面正文片段。`css` 和 `script` 可省略，脚本在正文就绪后执行。前端依赖请预先打包进声明的文件，图片、字体等可用 data URL。桌面容器在不授予同源权限的沙盒框架里加载页面，内容安全策略限制外部资源、表单提交和网络请求。页面通过独立的消息通道与宿主通信，没有通用桌面调用入口。页面处理键盘输入时请监听输入事件，并注意输入法的 `isComposing` 状态。

| 接口 | 用途 |
| --- | --- |
| `window.vox.mode` | `inline` 为插件页，`window` 为独立窗口，`overlay` 为只读悬浮层 |
| `window.vox.onUpdate(listener)` | 获取当前画面和后续更新，返回取消监听的函数 |
| `window.vox.interactive` | 当前页面能否给自己的进程发送事件 |
| `window.vox.send(value)` | 发送插件自己定义的 JSON 值，编码后最多 64 KiB。只送到提供该页的当前进程 |

监听器收到 `{revision, value, settings, streams}`。`value` 是进程通过 `view` 提交的最新 JSON，初始为 null。没有进程也能用 `settings` 和 `streams`。`accepts` 列出可选的信息类型，用户可逐路勾选最多 32 路。撤销勾选或结束来源会从下一份画面中移除该路，重新打开的同名流需要重新选择。

`streams` 中每项带本次流的 `id`、`kind` 和 `samples`。按来源可能还有 `session`、`source`、`track`、`speaker`、`language`、`rate`、`received`。每个样本有跨来源排序的 `order` 和下表所列的 `value`。字幕保留本次流最近六行，修订保持首次出现的顺序。其他类型只保留获准后最新一帧。界面会合并更新，需要逐帧处理声音或接收全部事件时使用进程端口。

原生悬浮层独立运行，透明区域和文字都允许鼠标穿透，不获取键盘焦点。桌面需支持 Wayland 的 layer-shell 协议，或启用合成及输入区域支持的 X11。缺少支持时会显示原因，用户仍可选择独立窗口。悬浮层只接收本页的资源和画面，页面中的控件无法在悬浮时操作。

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
- 每个端口有 `id`、`name`、`kind`。可用 `language` 限定语种。语言用小写代码，如 `zh`、`en`。没有语言信息的输入不能满足指定语言的请求。
- 可选 `settings` 是一组含 `id`、`label`、可选 `default` 和 `hint` 的字符串选项。可按需添加 `views`。没有 `entry` 时只能使用页面，不能声明进程输入输出端口。

## 消息

进程通过标准输入输出交换 UTF-8 JSON 行。Vox 启动进程后先发 `{"op":"start","settings":{...},"paused":true}`。空设置、false 和其他零值字段可能省略。插件在 8 秒内回复 `{"op":"ready"}`。每行都要刷新输出缓冲，单行上限 2 MiB。stdout 只放协议消息。停用时进程会被终止。

以下操作从插件发往 Vox。

| 操作 | 含义 |
| --- | --- |
| `open` | 使用已声明的输入 `id` 和本进程单调递增的正整数 `stream` 打开来源。可填写 `session`、`track`、`source`、`speaker`、`language`。声音还要填写采样率 `rate` |
| `data` | 按 `id`、`stream` 提交 `value`。同一输入重新打开后，旧编号的数据会丢弃 |
| `close` | 结束该 `id` 和 `stream`，同时撤回依赖它的去向与本机处理 |
| `subscribe` | 声明需要的输出 `id`、可选 `language` 和实际可知的接收者 `target`。用户在 Vox 中选择符合条件的来源。再次声明会撤销旧授权 |
| `unsubscribe` | 撤回该输出 `id` 的请求 |
| `status` | 用 `status` 提供简短运行状态 |
| `view` | 用 `id` 指定本插件声明的页面，`value` 是自定义的完整 JSON 状态。新窗口打开时读取最新状态 |

一个端口可以同时用于多个来源或接收者。此时 `open`、`subscribe`、`unsubscribe` 用 `port` 引用清单里的端口名，`id` 区分各个实例。当前每个进程最多同时有 128 路输入和 128 项订阅。

Vox 通过 `deliver` 交付获准的结果，附带输出 `id`、Vox 编的 `stream`、语言或采样率及 `value`。显示端按 `stream`、角色和字幕 ID 更新原行。收到 `end` 时清空该路。暂停时 Vox 发 `pause`，其 `paused` 省略时表示恢复。暂停前尚未交付的外发队列及暂停期间的内容不会补发。本机显示仍可接收最新字幕。页面调用 `window.vox.send(value)` 时，提供该页的进程收到 `{"op":"event","id":"页面标识","value":...}`。Vox 填写页面标识，不解析插件自定义的业务字段。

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

## 连接自建服务

按[多人协作](collaboration.md#多人信息流)签发每台机器的 `session`、`flow` 凭证。若要用桌面字幕，签发相同的 `-kind captions -lang en`，接收端不需要模型密钥。每台机器把自己的 `.flow` 文件放进单独的目录，凭证和身份文件权限设为 600。

1. 安装「协作连接」。将地址、设备身份文件路径、会话凭证文件路径和收发凭证目录填入设置。留空身份路径时沿用本机 Vox 身份。
2. 启用插件后，发布方先点「连接服务」，接收方随后连接。若发布方上线较晚，接收方点「重新接收」。
3. 发布方在「去向」核对信息类型、语言和获准的接收者，再选择本机来源。目标显示凭证允许的受众，实际接收还需对方在线并确认。用服务方额度代译时，发布方选择原声，服务端处理后才分发译文。插件目前不读取用户的长期密钥，受限的用户临时额度可通过[命令行](collaboration.md#使用用户临时授权)使用。
4. 收到的字幕可以在已启用的显示插件里勾选，也可交给其他获准的本机去向。更换显示位置不发起模型调用。服务断开时释放相应的流，本机抓音独立运行。
