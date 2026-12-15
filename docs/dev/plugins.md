# 桌面插件

Vox 启动独立的可执行文件，通过标准输入输出交换 UTF-8 JSON 行。进程可以用任意语言编写。Vox 管理数据去向，插件不需要知道其他插件的名字。最小的无界面输出见 [OSC 聊天框](../../app/plugins/osc/chat.py)，有输入、显示和操作的功能页见 [字幕便笺](../../app/plugins/notebook/notebook.py)，连接服务的例子见 [协作连接](../../app/plugins/link)。

## 安装和信任范围

在「插件」页安装本地文件夹。Vox 只复制根目录中的 `plugin.json` 和清单指定的一个入口文件。脚本需要有解释器声明，系统须已安装解释器。安装后默认停用。启用和设置会保存，外发授权只对当前来源、当前请求有效。更改插件设置会重启运行中的进程。

**只启用可信插件。** 进程以当前系统用户身份运行，可以使用该用户可访问的文件和网络。Vox 不通过协议提供模型密钥。设置以明文保存并回显，请只填普通选项或指向私有凭证的文件路径。暂停只影响经 Vox 向他人交付的内容。已经交付的数据无法追回，游戏自己的语音和独立程序自行发出的数据也不受影响。

## 最小清单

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
- 可选 `settings` 是一组含 `id`、`label`、可选 `default` 和 `hint` 的字符串选项。声明 `"page":true` 后可提供独立的操作页。页面只接受文本、条目、按钮和输入框。实现自有界面的进程也可以不提供此页。

## 消息

Vox 启动进程后先发 `{"op":"start","settings":{...},"paused":true}`。空设置、false 和其他零值字段可能省略。插件在 8 秒内回复 `{"op":"ready"}`。每行都要刷新输出缓冲，单行上限 2 MiB。stdout 只放协议消息。停用时进程会被终止。

以下操作从插件发往 Vox。

| 操作 | 含义 |
| --- | --- |
| `open` | 使用已声明的输入 `id` 和本进程单调递增的正整数 `stream` 打开来源。可填写 `session`、`track`、`source`、`speaker`、`language`。声音还要填写采样率 `rate` |
| `data` | 按 `id`、`stream` 提交 `value`。同一输入重新打开后，旧编号的数据会丢弃 |
| `close` | 结束该 `id` 和 `stream`，同时撤回依赖它的去向与本机处理 |
| `subscribe` | 声明需要的输出 `id`、可选 `language` 和实际可知的接收者 `target`。用户在 Vox 中选择符合条件的来源。再次声明会撤销旧授权 |
| `unsubscribe` | 撤回该输出 `id` 的请求 |
| `status` | 用 `status` 提供简短运行状态 |
| `page` | 提交 `page` 的完整快照，包含 `title`、可选的 `detail`、`rows` 和 `actions`，字段见 [协议类型](../../app/plugin/protocol.go) |

一个端口可以同时用于多个来源或接收者。此时 `open`、`subscribe`、`unsubscribe` 用 `port` 引用清单里的端口名，`id` 区分各个实例。当前每个进程最多同时有 128 路输入和 128 项订阅。

Vox 通过 `deliver` 交付获准的结果，附带输出 `id`、Vox 编的 `stream`、语言或采样率及 `value`。显示端按 `stream`、角色和字幕 ID 更新原行。收到 `end` 时清空该路。暂停时 Vox 发 `pause`，其 `paused` 省略时表示恢复。暂停前尚未交付的外发队列及暂停期间的内容不会补发。本机显示仍可接收最新字幕。点击页面按钮时，只有提供该页的进程收到 `action`、按钮 `id` 与输入字符串 `value`。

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
2. 启用插件后，发布方先点「连接服务」，接收方随后连接。若发布方上线较晚，接收方点「重试未连接的接收」。
3. 发布方在「去向」核对信息类型、语言和获准的接收者，再选择本机来源。目标显示凭证允许的受众，实际接收还需对方在线并确认。用服务方额度代译时，发布方选择原声，服务端处理后才分发译文。插件目前不读取用户的长期密钥，受限的用户临时额度可通过[命令行](collaboration.md#使用用户临时授权)使用。
4. 收到的字幕可在「字幕」页打开悬浮窗，也可在本机显示插件的「去向」选择同一路字幕。更换显示位置不发起模型调用。服务断开时释放相应的流，本机抓音独立运行。
