# 兼容接口（稳定）

让现成的 OpenAI / Anthropic 客户端把 base_url 指到 Vox 就能用。这些接口**承诺稳定**：跟着上游格式走，Vox 自己不改形状。代码在 `gateway/compatgw/`，本页以代码为准。

| 端点 | 格式 | 代码 |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions（含 SSE） | `chat.go` |
| `POST /v1/responses` | OpenAI Responses（含 SSE） | `responses.go` |
| `POST /v1/messages` | Anthropic Messages（含 SSE） | `messages.go` |
| `GET /v1/models`、`GET /v1/models/{id}` | OpenAI 或 Anthropic 模型列表（按请求头分） | `models.go` |
| `GET /v1/realtime` | OpenAI Realtime（GA，WebSocket） | `realtime.go` |
| `GET /v1/realtime/translations` | OpenAI Realtime Translation（WebSocket） | `translations.go` |
| `POST /v1/audio/transcriptions` | OpenAI 整段转写（上传 WAV） | `audio.go` |
| `POST /v1/audio/speech` | OpenAI 合成语音（回 wav / pcm） | `audio.go` |
| `POST /v1/images/generations` | OpenAI 生图（回 `b64_json`） | `images.go` |

`/v1/audio/*`、`/v1/images/generations` 是 2026-12-11 新加的，照 openai-python 3.66 的类型写、用官方 SDK 打 echo 验过；算不算进「承诺稳定」还要用户确认（见 ROADMAP 待讨论）。

共同规则：

- **`model` 填 Vox 的 profile 名**（`GET /v1/models` 或 `/v1/profiles` 能看到）。
- **SDK 设置**：OpenAI SDK `base_url = http://127.0.0.1:8080/v1`；Anthropic SDK `base_url = http://127.0.0.1:8080`（它自己拼 `/v1/messages`）。API Key 都填本机令牌，见 [auth.md](auth.md)。
- **不支持就报错**：会改变语义而 Vox 做不到的参数（工具调用、多候选、logprobs、图片、thinking……）回 400，不悄悄忽略。只是提示性质、不影响输出的字段直接丢掉。
- **对话接口只传文本**：Chat / Responses / Messages 里的图片、文件、音频内容片段一律 400。音频、图片走下面的 [音频与图片](#音频与图片) 几个接口。
- HTTP 请求体上限 8 MiB（上传录音 25 MB），单次调用超时 5 分钟。

下面的例子都假设已经按 [README.md](README.md) 起了内核，并 `export VOX_TOKEN=$(cat ~/.config/vox/token)`。Python 例子需要 `pip install "openai[realtime]" anthropic`。

## 错误

HTTP 状态码由 `gateway.HTTPStatus` 决定，三种 HTTP 格式共用：

| 情况 | 状态码 | `code`（OpenAI 格式） |
|---|---|---|
| 令牌缺失 / 不对 | 401 | `invalid_api_key` |
| 浏览器 Origin 不在白名单 | 403 | — |
| 请求格式错、不支持的参数、driver 判定的坏输入（`contract.ErrBadInput`，如 dashscope 的空输入；echo 不拦）、profile 不支持该形态 | 400 | — |
| profile 不存在 | 404 | `model_not_found` |
| `X-Vox-Tenant` 指向不存在的租户 | 401 | — |
| 租户会话数到上限 | 429 | — |
| `previous_response_id`（续接句柄找不到） | 409 | `thread_not_found` |
| 超时 | 504 | — |
| 上游错误（`contract.UpstreamError`） | 按 driver 归的类：参数错 / 内容审核 400、鉴权 401、无权或欠费 403、没这个模型 404、限流 429、上游故障 502 | 厂商原始错误码，如 `Arrearage` |
| 其他（网络断、driver 内部错） | 502 | — |

错误体：

- OpenAI 格式：`{"error":{"message":…,"type":…,"code":…,"param":null}}`；`type` 是 `rate_limit_error`（429）、`server_error`（≥500）或 `invalid_request_error`。
- Anthropic 格式：`{"type":"error","error":{"type":…,"message":…}}`；`type` 按状态码取 `authentication_error` / `permission_error` / `not_found_error` / `rate_limit_error` / `timeout_error` / `api_error` / `invalid_request_error`。

**流式**：响应头推迟到第一个文本增量才写，所以一开始就出的错（空输入、上游鉴权失败……）仍然是正常的 HTTP 错误。已经开始输出后再出错，只能在流里报：Chat 发一条 `data: {"error":{…}}`，Responses 发 `response.failed`，Messages 发 `event: error`。三家官方 SDK 都会把它们抛成异常。

## 结束原因（turn_end）

driver 在一轮输出结束时发 `turn_end` 控制帧（`contract.TurnEnd`，见 [protocol.md](protocol.md)），各格式按下表换成自己的字段。driver 没发时按 `stop` 处理。

| `turn_end.reason` | Chat `finish_reason` | Responses `status` | Messages `stop_reason` | Realtime `response.status` |
|---|---|---|---|---|
| `stop` | `stop` | `completed` | `end_turn` | `completed` |
| `length` | `length` | `incomplete`，`incomplete_details.reason = max_output_tokens` | `max_tokens` | `incomplete`，`status_details.reason = max_output_tokens` |
| `content_filter` | `content_filter` | `incomplete`，`reason = content_filter` | `refusal` | `incomplete`，`reason = content_filter` |
| `interrupted` | `stop` | `completed` | `end_turn` | `cancelled`，`reason = turn_detected` |
| `error` | 整个请求失败（502，`code` 是 driver 给的错误码） | 同左 | 同左 | `failed`，会话继续 |

命中 stop 序列时上游只说 stop，所以 Messages 报 `end_turn` 而不是 `stop_sequence`。

## Chat Completions

认领的字段：

- `model`、`stream`、`stream_options.include_usage`。
- `messages`：角色 `system` / `developer`（当 system）/ `user` / `assistant` / `tool`；`content` 是字符串、`[{type:"text"}]` 数组或 null。消息里带 `tool_calls` 回 400。

回 400 的参数（取「等于没开」的值时放行）：`tools`（`[]`）、`functions`（`[]`）、`tool_choice`（`none` / `auto`）、`function_call`（`none` / `auto`）、`n`（`1`）、`logprobs`（`false`）、`modalities`（`["text"]`）；`top_logprobs`、`audio` 出现就 400。`parallel_tool_calls` 丢掉。

**其余字段原样交给 driver**（`temperature`、`top_p`、`max_tokens`、`stop`、`seed`、`response_format`……）。Chat 是唯一这样做的格式，因为参数名本来就是文本 driver 那套：dashscope / openai driver 把它们合并进上游请求体，上游不认的由上游报错；echo 只认 `max_tokens`（按字符截断）。

输出：`finish_reason` 见上表；有用量时带 `usage`（流式要 `include_usage`，在 `[DONE]` 前单独一块）。

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key=os.environ["VOX_TOKEN"])
r = client.chat.completions.create(model="echo", messages=[{"role": "user", "content": "你好"}], max_tokens=1)
print(r.choices[0].message.content, r.choices[0].finish_reason)  # 你 length（echo 按字符截断）

for chunk in client.chat.completions.create(model="echo", messages=[{"role": "user", "content": "hello"}], stream=True):
    if chunk.choices:
        print(chunk.choices[0].delta.content or "", end="")
print()
```

## Responses

认领的字段：

- `model`、`stream`、`instructions`（作为第一条 system 消息）、`metadata`（原样回显）。
- `input`：字符串，或 message 条目数组（`type` 省略或为 `message`；角色 `system` / `developer` / `user` / `assistant`；内容是字符串或 `input_text` / `output_text` 片段）。
- `max_output_tokens`（交给 driver 时改名 `max_tokens`）、`temperature`、`top_p`。
- `store`：只校验类型，响应里一律回 `false`——Vox 不存响应。
- `previous_response_id`：映射成续接句柄 `Call.Thread`；目前内核不产生句柄，所以总是回 **409 `thread_not_found`**，提示把完整历史放进 `input` 重发。

放行的默认值：`tools: []`、`tool_choice: none/auto`、`text: {format:{type:"text"}}`（`verbosity` 只能是 `medium`）、`truncation: disabled`。丢掉：`user`、`safety_identifier`、`prompt_cache_key`、`service_tier`、`parallel_tool_calls`、`stream_options`。**其余字段一律 400**。

流式事件：`response.created` → `response.output_item.added` → `response.content_part.added` → `response.output_text.delta`… → `response.output_text.done` → `response.content_part.done` → `response.output_item.done` → `response.completed`（截断 / 过滤时是 `response.incomplete`）。每个事件带递增的 `sequence_number`。

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key=os.environ["VOX_TOKEN"])
r = client.responses.create(model="echo", input="hello", instructions="你是回声")
print(r.output_text, r.status)  # 你是回声hello completed（echo 把 system 消息也回出来）

with client.responses.stream(model="echo", input="streamed") as s:
    for ev in s:
        if ev.type == "response.output_text.delta":
            print(ev.delta, end="")
print()
```

## Messages（Anthropic）

认领的字段：`model`、`messages`（角色只能 `user` / `assistant`，内容是字符串或 `text` 块）、`system`（字符串或 `text` 块）、`max_tokens`（**必填**，正整数，和 Anthropic 一致）、`stream`、`temperature`、`top_p`、`top_k`、`stop_sequences`（交给 driver 时改名 `stop`）。

放行的默认值：`tools: []`、`tool_choice: {type: none/auto}`、`thinking: {type: disabled}`。丢掉：`metadata`、`service_tier`，以及 `text` 块上的 `cache_control`。**其余字段一律 400**。

`usage` 按 Anthropic 口径：`input_tokens` 不含缓存读写。流式事件：`message_start`（用量填 0）→ `content_block_start` → `content_block_delta`… → `content_block_stop` → `message_delta`（`stop_reason` + 真实用量）→ `message_stop`。

没做：`/v1/messages/count_tokens`（Vox 没有上游模型的分词器，估不准）、浏览器里 Anthropic SDK 需要的 CORS 头。

```python
import os
import anthropic

client = anthropic.Anthropic(base_url="http://127.0.0.1:8080", api_key=os.environ["VOX_TOKEN"])
m = client.messages.create(model="echo", max_tokens=100, messages=[{"role": "user", "content": "hi"}])
print(m.content[0].text, m.stop_reason)  # hi end_turn

with client.messages.stream(model="echo", max_tokens=100, messages=[{"role": "user", "content": "streamed"}]) as s:
    for text in s.text_stream:
        print(text, end="")
print()
```

## /v1/models

OpenAI 列表格式，`id` 是 profile 名，`owned_by` 是 `vox`。**列出全部 profile**（文本、识别、实时翻译、实时对话……），插件和外部工具按能力挑。

声明了能力的 profile 多给几项，插件据此挑模型、填参数：`description`（这个模型能做什么的中文说明：输入输出、调用方式、语种、功能和限制，来自 driver 的已知模型表；自定义地址上手填的模型名没有）；`modes`（能用的调用方式：`unary` / `stream` / `duplex`）；`input_kinds` / `output_kinds`（收、出哪几类帧：`text` / `audio` / `image`；出 `image` 的经 `/v1/images/generations` 调，出 `audio` 又能 `unary` / `stream` 的是合成语音，经 `/v1/audio/speech` 调）；`live_translate`（`contract.LiveTranslate` 原样，经 `/v1/realtime/translations` 或 `/v1/realtime` 调）；`transcribe`（`contract.Transcribe` 原样：`languages`、`any_language`、`auto_language`、`diarize`、`vocabulary`，经 [转写会话](#realtime-转写会话v1realtimeintenttranscription) 调，`unary` = 手动提交一段识别一段，`duplex` = 服务端断句；`unary` 的也能经 `/v1/audio/transcriptions` 整段转写）。统一参数 `source_language`、`vocabulary`（字符串数组）、`diarize` 经 `?params=` 传，模型不支持的会报错。

profile 声明了上游模型（`Spec.Upstream`）且模型目录里查得到时，多给：`upstream`、`name`、`context_length`、`max_input_tokens`、`max_output_tokens`、`input_modalities`、`output_modalities`、`status`、`pricing`（`currency` + 各计价项 `{price, per}` + 长上下文分档 `tiers`）；`created` 是发布日期。官方客户端只读基本四项，多出的字段会被忽略。注意 `input_modalities` 是上游模型的能力，兼容接口目前只传文本。

```sh
curl -s localhost:8080/v1/models -H "Authorization: Bearer $VOX_TOKEN"
```

`GET /v1/models/{id}` 回单个模型（同样的字段），只认列表里有的 profile，没有回 404 `model_not_found`。

### Anthropic 格式

请求带 `anthropic-version` 头（Anthropic SDK 每个请求都带）时，`/v1/models` 和 `/v1/models/{id}` 回 Anthropic 格式，错误也是 Anthropic 格式。只列能经 `/v1/messages` 做文本对话的 profile（声明了 Unary / ServerStream、收发文字、又不是识别 / 翻译这类收语音的模型，以及没声明能力的，如 echo；合成语音、生图模型不列），按名字排序；其余回 404。

每项：`type: "model"`、`id`（profile 名）、`display_name`（目录里的展示名，查不到用 profile 名）、`created_at`（发布日期，查不到是 `1970-01-01T00:00:00Z`）、`lifecycle`（目录标了 deprecated 的是 `deprecated`，其余 `active`），目录里查得到时还有 `max_input_tokens`（上下文窗口）、`max_tokens`（单次最大输出）。`capabilities` 不给（那是 Anthropic 自家功能的清单）；`deprecated_at`、`retires_at`、`line` 是 null。价格等 Vox 附加字段只在 OpenAI 格式里有。

分页：`after_id` / `before_id`（不能同时给）、`limit`（1–1000，默认 20），回 `has_more` / `first_id` / `last_id`，SDK 的自动翻页能用。过滤 `lifecycle[]`，不给时列 active + deprecated。游标指向不存在的 profile、`limit` 越界、未知查询参数回 400；`anthropic-workspace-id` 头回 400（Vox 没有工作区，选租户用 `X-Vox-Tenant`）。`anthropic-beta` 头和 `client.beta.models` 带的 `?beta=true` 放行，结果一样。

```python
import os
import anthropic

client = anthropic.Anthropic(base_url="http://127.0.0.1:8080", api_key=os.environ["VOX_TOKEN"])
for m in client.models.list():          # 自动翻页
    print(m.id, m.display_name, m.lifecycle, m.max_input_tokens)
print(client.models.retrieve("echo").display_name)
```

## Realtime（`/v1/realtime`）

`GET /v1/realtime?model=<profile>[&params=<URL 编码的 JSON>]`，一条 WebSocket = 一个 Duplex 会话。事件形状对照 openai-python 3.65 的 GA 类型。profile 必须支持 Duplex；没声明能力的（echo）按 24 kHz 单声道 PCM16 处理。

**会话推迟打开**：Vox 会话在第一段音频或第一次 `response.create` 时才打开，因为交给 driver 的参数打开时就定死了。打开后再改 `instructions`、`audio.output.voice`、`audio.input.transcription.language` 回 error；`output_modalities`、`turn_detection`、是否推原文识别随时可改。

**交给 driver 的参数**：`?params=` 的 JSON 对象（driver 自己的参数名，如 `target_language`），再叠上 `audio.output.voice` → `voice`、`audio.input.transcription.language` → `source_language`。`instructions` 在会话打开后作为一条 system 消息送进去。

客户端事件：

| 事件 | 支持情况 |
|---|---|
| `session.update` | `type`（只能 `realtime`）、`model`（必须等于 URL 里的）、`instructions`、`output_modalities`（`["audio"]` 或 `["text"]`）、`audio.input.format` / `audio.output.format`（只认 `audio/pcm` 24 kHz）、`audio.input.transcription`（`{model, language}` 开 / `null` 关；`model` 只是开关，原样回显）、`audio.input.turn_detection`（`server_vad` / `semantic_vad` / `null`）、`audio.output.voice`（字符串）。放行默认值：`tools: []`、`tool_choice`、`max_output_tokens: "inf"`、`include: []`、`truncation: "auto"`、`speed: 1`、`create_response` / `interrupt_response: true`；丢掉 `tracing`、`parallel_tool_calls`。其余（降噪、VAD 调参、自定义音色对象……）回 error。 |
| `input_audio_buffer.append` | 24 kHz PCM16，按模型要的采样率重采样。server_vad 下直接流给模型；手动模式下在网关里攒着（上限 5 分钟）。 |
| `input_audio_buffer.commit` / `.clear` | 只在 `turn_detection: null` 时可用。 |
| `conversation.item.create` | 只认 `message` 条目：user / system 用 `input_text`，assistant 用 `output_text`；只能追加到末尾。条目等到 `response.create` 才送进模型。 |
| `response.create` | 可带 `output_modalities`、`metadata`、`audio.output`（音色必须和会话一致）。同时只能有一个 response。 |
| `response.cancel` | 给模型发 `interrupt`，response 以 `cancelled` / `client_cancelled` 结束。 |
| 其他 | `conversation.item.delete` / `truncate` / `retrieve`、`output_audio_buffer.clear`、工具 / MCP、out-of-band response、单次 response 的 `instructions`、`max_output_tokens` 上限、G.711、加入通话（`?call_id=`）回 error。转写会话（`?intent=transcription`）见下一节。 |

**断句**：默认 `server_vad`——Vox 的实时模型自己断句，模型一有输出网关就开一个 response 装它。`turn_detection: null` 是手动模式（按住说话）：commit 成条目，`response.create` 才送进模型。

**response 什么时候结束**：driver 发 `turn_end` 就立即结束（status 见上面「结束原因」表）。从没发过 `turn_end` 的 driver，模型安静 1 秒就收尾；`response.create` 之后 10 秒没输出也收尾。

输出映射：PCM16 音频 → `response.output_audio.delta`（重采样到 24 kHz；模态是 text 时丢弃）；文本增量 → `response.output_audio_transcript.delta`（模态 audio）或 `response.output_text.delta`（模态 text）；译文字幕快照 → 同上（按快照算增量，模型改写已出的字时增量停发，`*.done` 里给定稿全文）；原文字幕快照 → `conversation.item.input_audio_transcription.delta` / `.completed`（开了 transcription 才推）。

会话因错误结束时发一个 `error` 事件后关闭连接。

```python
import asyncio, os
from openai import AsyncOpenAI

async def main():
    client = AsyncOpenAI(base_url="http://127.0.0.1:8080/v1", api_key=os.environ["VOX_TOKEN"])
    async with client.realtime.connect(model="echo") as conn:
        await conn.session.update(session={"type": "realtime", "output_modalities": ["text"]})
        await conn.conversation.item.create(
            item={"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello realtime"}]})
        await conn.response.create()
        async for ev in conn:
            if ev.type == "response.output_text.delta":
                print(ev.delta, end="")
            elif ev.type == "response.done":
                print(" |", ev.response.status)  # hello realtime | completed
                break
            elif ev.type == "error":
                raise RuntimeError(ev.error)

asyncio.run(main())
```

## Realtime 转写会话（`/v1/realtime?intent=transcription`）

`GET /v1/realtime?intent=transcription[&model=<profile>][&params=<URL 编码的 JSON>]`。只做语音识别：推音频，回识别结果，没有 response。官方 SDK：`client.realtime.connect(extra_query={"intent": "transcription"})`。

**模型**：`?model=` 给了就用它；没给就用 `session.update` 的 `audio.input.transcription.model`（值是 profile 名）。定下之前推音频回 error；第一次推音频之后不能再换模型、语种和断句模式。`transcription.language` → driver 参数 `source_language`，再叠 `?params=`。

**断句**：`server_vad` / `semantic_vad` 要 profile 能做 Duplex：音频边到边送，模型断出的每一句发 `input_audio_buffer.committed`、条目、`conversation.item.input_audio_transcription.delta`、`.completed`。`turn_detection: null` 要 profile 能做 Unary：append 攒着，每次 commit 交给一次 Unary 调用，结果整段发 delta + completed。默认按 profile 能力选（能 Duplex 就 server_vad），`session.created` 里如实写。

**用量**：`.completed` 的 `usage` 在 driver 报了 token 时是 `{type: tokens}`，否则 `{type: duration}`（driver 报的输入音频秒数，没报就按送进去的音频算）。识别失败发 `.failed`，连接不断。

不支持（回 error）：`prompt` / `keywords` / `languages` / `delay`、logprobs、降噪、关掉 transcription、VAD 调参、VAD 模式下的 commit / clear、`response.*` / `conversation.*` 等其他事件。词表、分说话人走 `?params=`（见 [/v1/models](#v1models)）；分说话人的逐段标签只在 driver 的原文字幕（`Caption.Speaker`）里，OpenAI 事件里没有对应字段，转写会话只给全文。脚本：`gateway/compatgw/testdata/transcription_sdk.py`（官方 Python SDK 打 echo 的 `asr` 模式）。

真测：`qwen-audio-3.1-asr-flash`（手动提交）跑通过一次，`gateway/compatgw/live_dashscope_test.go`（默认跳过，`VOX_LIVE_DASHSCOPE=1` 才跑）。

## Realtime Translation（`/v1/realtime/translations`）

`GET /v1/realtime/translations?model=<profile>[&params=<URL 编码的 JSON>]`。连续翻译：客户端一直推音频，服务端一直推译音和译文，没有 response、条目、断句。profile 必须收音频。事件对照 openai-python 3.65 的 `realtime_translation_*` 和 openai-node 7.71 的 `OpenAIRealtimeTranslationWS`。

| 方向 | 事件 |
|---|---|
| 客户端 → | `session.update`：`audio.output.language` → driver 参数 `target_language`；`audio.input.transcription`（`{model}` 开 / `null` 关）→ 是否推原文；`audio.input.noise_reduction` 回 error |
| | `session.input_audio_buffer.append`：24 kHz PCM16 单声道 |
| | `session.close`：输入结束，等模型说完，回 `session.closed` 后正常关闭 |
| ← 服务端 | `session.created` / `session.updated`（`type: translation`）、`session.output_audio.delta`（24 kHz PCM16）、`session.output_transcript.delta`（译文）、`session.input_transcript.delta`（原文，开了 transcription 才推）、`session.closed`、`error` |

其余事件回 error（`code: unsupported_event`）。会话同样推迟到第一段音频才打开，打开后再改目标语种回 error。原文语种 OpenAI 的接口里没有，要指定就走 `?params={"source_language":"zh"}`；只出文字（不生成译音）OpenAI 的接口里也没有，模型能只出文字时走 `?params={"modality":"text"}`，这时没有 `session.output_audio.delta`。增量只追加：模型改写已发出的字时，这一句后续增量停发。`expires_at` 回 0（Vox 会话不过期）。driver 的 `turn_end` 只看 `error`：某段翻译失败而会话还在时回一个 `error` 事件。

openai-node 的 `OpenAIRealtimeTranslationWS` 只认 https，直连本机明文 Vox 需要自己加一层 TLS；Python SDK 没有这个限制。

```python
import asyncio, base64, math, os, struct
from openai import AsyncOpenAI

async def main():
    client = AsyncOpenAI(base_url="http://127.0.0.1:8080/v1", api_key=os.environ["VOX_TOKEN"])
    tone = b"".join(struct.pack("<h", int(8000 * math.sin(2 * math.pi * 440 * i / 24000))) for i in range(24000))
    async with client.realtime.translations.connect(model="echo") as conn:
        await conn.session.update(session={"audio": {"output": {"language": "en"}}})
        for off in range(0, len(tone), 9600):  # 200 ms 一块
            await conn.session.input_audio_buffer.append(audio=base64.b64encode(tone[off:off + 9600]).decode())
        await conn.session.close()
        got = 0
        async for ev in conn:
            if ev.type == "session.output_audio.delta":
                got += len(base64.b64decode(ev.delta))
            elif ev.type == "session.closed":
                print("audio back:", got, "bytes")  # echo 原样送回 48000 字节
                break

asyncio.run(main())
```

## 音频与图片

三个 HTTP 接口，形状对照 openai-python 3.66 的 `types/audio`、`image_generate_params.py` / `images_response.py`。调用形状（模型收什么帧、出什么帧、统一参数名）见 [drivers.md](drivers.md#合成语音与生成图片的约定)。三个接口都另收 `?params=<URL 编码的 JSON 对象>`：直接交给 driver 的参数（同 `/v1/realtime`），放 OpenAI 格式里没有的统一参数或厂商参数（分说话人 `diarize`、TTS 的 `language`、生图的 `negative_prompt`……）；和请求里映射出来的参数重名时回 400。用量照常由内核计费；转写和生图的响应另带 OpenAI 格式的 `usage`（driver 报了才有）。

脚本：`gateway/compatgw/testdata/media_sdk.py`（官方 Python SDK 打 echo 的 `asr` / `tts` / `image` 模式，2026-12-11 用 openai 3.66.0 跑过）。三家厂商的 driver 目前都还没有合成语音、生图模型；识别模型经这个接口**只用 echo 验过**。

### `/v1/audio/transcriptions`

multipart 表单，整段转写。profile 必须声明了 `transcribe`、能做 `unary`（只能 `duplex` 的识别模型请用转写会话）；没声明能力的（echo）按 24 kHz 单声道试。

| 字段 | 处理 |
|---|---|
| `model`、`file` | 必填。`file` **只收 WAV**（整数 PCM 8 / 16 / 24 / 32 位、浮点 32 / 64 位，多声道平均成单声道），重采样到模型的 `audio_in`。mp3、ogg、flac、m4a 等 Vox 没有纯 Go 解码器，回 400，提示先转：`ffmpeg -i in.mp3 -ac 1 -ar 16000 out.wav`。上限 25 MB |
| `language` | → `source_language`；模型声明了语种表时按表检查 |
| `keywords[]` | → `vocabulary`；模型不收词表或超过上限回 400 |
| `response_format` | `json`（默认，`{"text", "usage"}`，`usage` 是 `{type: tokens}` 或 `{type: duration}`，同转写会话）或 `text`（纯文本） |
| `stream` | 只能 `false` |
| 回 400 | `prompt`（Vox 的识别模型没有对应参数，人名术语请用 `keywords[]`）、`verbose_json` / `srt` / `vtt` / `diarized_json`（要时间戳或分段，整段识别只给全文）、`temperature`、`include[]`、`timestamp_granularities[]`、`chunking_strategy`、`languages[]`、`known_speaker_*`，以及其他没认领的字段 |

分说话人（`?params={"diarize":true}`）的逐段标签在 driver 的原文字幕里，这个接口只回全文。

### `/v1/audio/speech`

JSON，回音频字节。profile 必须声明 `audio_out`（pcm16 单声道）、能做 `unary` 或 `stream`；合成完整段才回响应。

| 字段 | 处理 |
|---|---|
| `model`、`input` | 必填 |
| `voice` | 字符串或 `{"id": …}` → `voice` |
| `instructions` | → `instructions`；`speed` → `speed`（`1` 不传）。模型不支持时由 driver 回 400 |
| `response_format` | **必填**，`wav`（模型输出的采样率）或 `pcm`（和 OpenAI 一样 24 kHz 16 位单声道小端裸数据）。OpenAI 不填时是 mp3，Vox 没有 mp3 编码器，不悄悄换格式，所以要明说；`mp3` / `opus` / `aac` / `flac` 回 400 |
| `stream_format` | 只能 `audio`（`sse` 回 400） |
| 其他字段 | 400 |

### `/v1/images/generations`

JSON，回 `{"created", "data": [{"b64_json", "revised_prompt"?}], "output_format"?, "usage"?}`。profile 必须在 `output_kinds` 里声明 `image`、能做 `unary`。

| 字段 | 处理 |
|---|---|
| `model`、`prompt` | 必填 |
| `n` → `n`、`size` → `size`（`宽x高`；`auto` 不传）、`output_format` → `format` | 交给 driver，不支持的由 driver 回 400 |
| `quality`、`background`、`moderation`（`auto` 不传）、`style`、`output_compression` | 原样交给 driver |
| `response_format` | 只能 `b64_json`（`url` 回 400：Vox 不托管图片） |
| `stream`、`partial_images` | 只能 `false` / `0` |
| `user`、`safety_identifier` | 丢掉 |
| 其他字段 | 400 |

```python
import os
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key=os.environ["VOX_TOKEN"])
print(client.audio.transcriptions.create(model="asr", file=open("clip.wav", "rb")).text)
client.audio.speech.create(model="tts", input="你好", voice="alloy", response_format="wav").write_to_file("out.wav")
img = client.images.generate(model="img", prompt="a cat", size="512x512")
```

（`asr` / `tts` / `img` 是 echo 的 `{"asr":true}` / `{"tts":true}` / `{"image":true}` profile，配置见 `media_sdk.py` 文件头。）
