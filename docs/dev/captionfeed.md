# 字幕快照格式 v1（稳定）

Vox 各显示出口共用的字幕输入：悬浮窗、本机字幕页、观看平台、插件（VRChat 聊天框等）读的都是它，录制文件也是它。外部插件要显示或录制 Vox 的字幕，就按这个格式读写；桌面 App 的插件接口推的也是它（[plugins.md](plugins.md)）。代码在 `app/captionfeed/feed.go`（`captionfeed.Version = 1`）。

格式里**不带任何显示信息**：原文译文怎么配对、怎么排版、怎么动画，全由出口自己决定（Vox 自己的显示规则见 [caption-display.md](../caption-display.md)）。

## 快照

一条快照 = 某一路（`stream`）某一句（`id`）的原文或译文（`role`）**到目前为止的完整文本**。同一 `stream` + `id` + `role` 的后一条完整覆盖前一条，`final: true` 之后不会再有。接收方不用关心厂商是追加还是改写——直接替换即可。

| 字段 | 类型 | 说明 |
|---|---|---|
| `t` | 整数，毫秒 | 相对这份数据的起点（录制文件里 = 头里的 `start`，音频的 0 点也在这里）。文件里不减。 |
| `stream` | 字符串 | 哪一路。App 里 `listen` = 听懂别人、`speak` = 让别人听懂我；插件推来的路自取名字。 |
| `id` | 字符串 | 句子 ID，同一路内唯一 |
| `role` | `source` / `target` | 原文 / 译文（或模型的回答） |
| `ref` | 字符串，可选 | 仅译文：对应原文句子的 `id`（同一路内）。后续快照可能不再带，接收方按 `id` 记住。 |
| `text` | 字符串 | 这一侧这句话到目前为止的完整文本 |
| `final` | 布尔 | 这一侧这句话不会再变 |
| `speaker` | 字符串，可选 | 说话人名字（插件推来的多人字幕带它），显示出口拿来做句首标签。v1 里后加的可选字段 |

## 录制文件（jsonl）

第一行是头，之后每行一条快照，`t` 不减。

| 头字段 | 说明 |
|---|---|
| `vox` | 固定 `"captions"`，用来认出文件 |
| `v` | 格式版本，现在是 `1` |
| `start` | 起点时间（RFC 3339，UTC），即 `t = 0` |
| `streams` | 可选：已知各路 `[{id, from?, to?}]`，`from` 是源语种（`auto` = 自动识别），`to` 是目标语种。没列出的路也可能出现。 |
| `audio` | 可选：同一时间轴的音轨 `[{file, stream?, kind}]`，`file` 相对录制文件所在目录，`kind` 是 `input`（原声）或 `tts`（译音），0 点对齐 `t = 0` |
| `note` | 可选：给人看的说明 |

示例（`app/recordings/samples/game-night.jsonl` 开头，节选）：

```json
{"vox":"captions","v":1,"start":"2026-12-05T16:42:29.099905817Z","streams":[{"id":"listen","from":"auto","to":"zh"},{"id":"speak","from":"auto","to":"en"}],"audio":[{"file":"game-night.listen.ogg","stream":"listen","kind":"input"}]}
{"t":3573,"stream":"listen","id":"item_G2JHShdwXe7aIbdt9QNSp","role":"source","text":"Hey","final":false}
{"t":3578,"stream":"listen","id":"item_G2JHShdwXe7aIbdt9QNSp","role":"source","text":"Hey,","final":false}
{"t":3596,"stream":"listen","id":"item_R4aT9iQtmvBbGO7QZcEf6","role":"target","ref":"item_G2JHShdwXe7aIbdt9QNSp","text":"嘿","final":false}
```

## 版本规则

字段含义有不兼容变化时 `v` 加一；只加可选字段不加。读的一方要忽略不认识的字段，遇到不认识的 `v` 应该拒绝。

## 怎么产生

- 内核里字幕是 `KindText` 帧，`codec: caption`，载荷是 `contract.Caption`（`{role, id, ref?, text, final}`，没有 `t` / `stream`）。走[自家网关协议](protocol.md)能直接收到；`t` 和 `stream` 由接收方补。
- 录制：App 的开发参数 `-record <文件>`，或 `cd app && go run ./cmd/voxpipe -file <音频> -record <文件>`（把音频文件直接喂给 driver，需要 dashscope 密钥）。Go 里用 `captionfeed.Create(path, header)` + `Recorder.Record(stream, caption)`。
- 回放：`cd app && ./view.sh` 起本地观看平台。

读一份录制，按句子取最终文本：

```python
import json
lines = open("app/recordings/samples/game-night.jsonl", encoding="utf-8").read().splitlines()
head, last = json.loads(lines[0]), {}
assert head["vox"] == "captions" and head["v"] == 1
for line in lines[1:]:
    s = json.loads(line)
    last[(s["stream"], s["id"], s["role"])] = s  # 后一条覆盖前一条
finals = [s for s in last.values() if s["final"]]
print(len(finals), "final sentences;", finals[0]["role"], finals[0]["text"])
```
