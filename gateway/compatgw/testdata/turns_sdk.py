"""用官方 openai / anthropic Python SDK 真测：结束原因、上游错误映射、Realtime 的 turn_end、实时翻译接口。

echo 部分不需要任何厂商密钥；最后一项（上游错误）只有配置里有 dashscope 的 qwen profile 时才跑，
用的是真实的阿里云调用（欠费账号回 Arrearage）。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install "openai[realtime]" anthropic numpy
    cat > tenants.json <<'EOF'
    {"tenants":[{"id":"local","profiles":{
      "echo":    {"driver":"echo"},
      "echo16k": {"driver":"echo","config":{"audio":{"codec":"pcm16","rate":16000,"channels":1}}},
      "qwen":    {"driver":"dashscope","config":{"model":"qwen-flash"}},
      "lt":      {"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime"}}}}]}
    EOF
    set -a; . ./.env; set +a     # DASHSCOPE_API_KEY，只进进程环境
    go run ./cmd/vox -addr 127.0.0.1:18080 -config tenants.json -token-file ./token &
运行：
    venv/bin/python -I gateway/compatgw/testdata/turns_sdk.py http://127.0.0.1:18080/v1 "$(cat token)" [qwen [lt]]
"""

import asyncio
import base64
import sys
import time

import anthropic
import numpy as np
import openai
from openai import AsyncOpenAI, OpenAI
from openai.types.realtime import (
    RealtimeErrorEvent,
    RealtimeTranslationOutputAudioDeltaEvent,
    RealtimeTranslationSessionClosedEvent,
    RealtimeTranslationSessionCreatedEvent,
    RealtimeTranslationSessionUpdatedEvent,
)

BASE, TOKEN = sys.argv[1], sys.argv[2]
UPSTREAM = sys.argv[3] if len(sys.argv) > 3 else None
LIVE = sys.argv[4] if len(sys.argv) > 4 else None
RATE = 24000
oai = OpenAI(base_url=BASE, api_key=TOKEN, max_retries=0)
ant = anthropic.Anthropic(base_url=BASE.removesuffix("/v1"), api_key=TOKEN, max_retries=0)
MSG = [{"role": "user", "content": "hello vox"}]


def tone(seconds):
    t = np.arange(int(RATE * seconds)) / RATE
    return (8000 * np.sin(2 * np.pi * 440 * t)).astype("<i2").tobytes()


def test_finish_reasons():
    # echo 按字符截断：max_tokens=5 → "hello"，结束原因是长度上限。
    r = oai.chat.completions.create(model="echo", messages=MSG, max_tokens=5)
    assert r.choices[0].message.content == "hello" and r.choices[0].finish_reason == "length", r
    r = oai.chat.completions.create(model="echo", messages=MSG)
    assert r.choices[0].finish_reason == "stop", r
    chunks = list(oai.chat.completions.create(model="echo", messages=MSG, max_tokens=5, stream=True))
    assert "".join(c.choices[0].delta.content or "" for c in chunks if c.choices) == "hello"
    assert [c.choices[0].finish_reason for c in chunks if c.choices][-1] == "length"

    r = oai.responses.create(model="echo", input="hello vox", max_output_tokens=5)
    assert r.status == "incomplete" and r.incomplete_details.reason == "max_output_tokens" and r.output_text == "hello", r
    r = oai.responses.create(model="echo", input="hello vox")
    assert r.status == "completed" and r.incomplete_details is None, r
    events = list(oai.responses.create(model="echo", input="hello vox", max_output_tokens=5, stream=True))
    assert events[-1].type == "response.incomplete" and events[-1].response.incomplete_details.reason == "max_output_tokens", events[-1]

    m = ant.messages.create(model="echo", max_tokens=5, messages=MSG)
    assert m.stop_reason == "max_tokens" and m.content[0].text == "hello", m
    m = ant.messages.create(model="echo", max_tokens=100, messages=MSG)
    assert m.stop_reason == "end_turn", m
    with ant.messages.stream(model="echo", max_tokens=5, messages=MSG) as s:
        final = s.get_final_message()
    assert final.stop_reason == "max_tokens" and final.content[0].text == "hello", final
    print("finish reasons: ok (chat length/stop, responses incomplete/completed, messages max_tokens/end_turn, + streams)")


async def test_realtime_turn_end():
    # echo 每回一句文本就发 turn_end：response.done 不用等 1 秒的安静兜底。
    async with AsyncOpenAI(base_url=BASE, api_key=TOKEN).realtime.connect(model="echo") as conn:
        await conn.recv()
        await conn.session.update(session={"type": "realtime", "output_modalities": ["text"]})
        await conn.recv()
        waits = []
        for text in ("one", "two", "three"):
            await conn.conversation.item.create(
                item={"type": "message", "role": "user", "content": [{"type": "input_text", "text": text}]}
            )
            await conn.response.create()
            start, got = time.monotonic(), ""
            async for ev in conn:
                if isinstance(ev, RealtimeErrorEvent):
                    raise AssertionError(ev.error)
                if ev.type == "response.output_text.delta":
                    got += ev.delta
                if ev.type == "response.done":
                    assert ev.response.status == "completed" and got == text, (ev.response.status, got)
                    break
            waits.append(time.monotonic() - start)
        assert max(waits) < 0.5, waits
        print(f"realtime turn_end: ok, response.done after {', '.join(f'{w*1000:.0f}' for w in waits)} ms (idle fallback is 1000 ms)")


async def test_translations():
    client = AsyncOpenAI(base_url=BASE, api_key=TOKEN)
    async with client.realtime.translations.connect(model="echo16k") as conn:
        ev = await conn.recv()
        assert isinstance(ev, RealtimeTranslationSessionCreatedEvent) and ev.session.type == "translation", ev
        await conn.session.update(session={"audio": {"output": {"language": "en"}, "input": {"transcription": {"model": "x"}}}})
        ev = await conn.recv()
        assert isinstance(ev, RealtimeTranslationSessionUpdatedEvent) and ev.session.audio.output.language == "en", ev
        sent = tone(1.0)
        for off in range(0, len(sent), 9600):  # 200 ms 一块，按 OpenAI 的建议
            await conn.session.input_audio_buffer.append(audio=base64.b64encode(sent[off : off + 9600]).decode())
        await conn.send({"type": "response.create", "event_id": "bad1"})  # 翻译会话没有 response
        await conn.session.close()
        got, err = b"", None
        async for ev in conn:
            if isinstance(ev, RealtimeTranslationOutputAudioDeltaEvent):
                assert ev.sample_rate == RATE and ev.format == "pcm16", ev
                got += base64.b64decode(ev.delta)
            elif isinstance(ev, RealtimeErrorEvent):
                err = ev.error
            elif isinstance(ev, RealtimeTranslationSessionClosedEvent):
                break
        assert err is not None and err.code == "unsupported_event" and err.event_id == "bad1", err
        a = np.frombuffer(sent, "<i2").astype(float)[2000:-2000]
        b = np.frombuffer(got, "<i2").astype(float)
        corr = max(np.dot(a, b[lag : lag + len(a)]) / np.sqrt(np.dot(a, a) * np.dot(b[lag : lag + len(a)], b[lag : lag + len(a)]))
                   for lag in range(2000 - 400, 2000 + 400) if lag + len(a) <= len(b))
        assert abs(len(sent) - len(got)) <= RATE // 50 * 2 and corr > 0.99, (len(sent), len(got), corr)
        print(f"translations: ok, {len(got)} bytes back (24k→16k→24k) corr={corr:.4f}, unsupported event → error, session.closed")


def test_upstream_error(profile):
    # 阿里云欠费账号的真实回应：上游 HTTP 400 + Arrearage，按官方 SDK 的对照表是「被拒」（403）。
    for name, call in (
        ("chat", lambda: oai.chat.completions.create(model=profile, messages=MSG)),
        ("chat stream", lambda: list(oai.chat.completions.create(model=profile, messages=MSG, stream=True))),
        ("responses", lambda: oai.responses.create(model=profile, input="hi")),
    ):
        try:
            call()
        except openai.PermissionDeniedError as e:
            assert e.status_code == 403 and e.code == "Arrearage", (e.status_code, e.code, e.body)
            print(f"upstream error ({name}): ok, {e.status_code} code={e.code}: {e.message[:90]}")
            continue
        raise AssertionError(f"{name}: no error")
    try:
        ant.messages.create(model=profile, max_tokens=10, messages=MSG)
    except anthropic.PermissionDeniedError as e:
        assert e.status_code == 403 and e.body["error"]["type"] == "permission_error" and "Arrearage" in e.message, e.body
        print(f"upstream error (anthropic): ok, {e.status_code} {e.body['error']['type']}: {e.body['error']['message'][:90]}")
        return
    raise AssertionError("anthropic: no error")


async def test_translations_live(profile):
    # 真实的阿里云实时翻译走一遍翻译接口的生命周期：session.created → session.updated → 音频 →
    # session.close → 上游 session.finished → session.closed。纯音调里没有语音，不会有译文；
    # 2026-12-06 实测欠费账号的实时翻译握手和收尾都正常，不回 Arrearage，所以这里测不到上游错误。
    async with AsyncOpenAI(base_url=BASE, api_key=TOKEN).realtime.translations.connect(model=profile) as conn:
        assert (await conn.recv()).type == "session.created"
        await conn.session.update(session={"audio": {"output": {"language": "en"}}})
        assert (await conn.recv()).type == "session.updated"
        sent = tone(1.0)
        for off in range(0, len(sent), 9600):
            await conn.session.input_audio_buffer.append(audio=base64.b64encode(sent[off : off + 9600]).decode())
            await asyncio.sleep(0.2)  # 按真实时间推，上游是实时模型
        await conn.session.close()
        types = []
        async for ev in conn:
            types.append(ev.type)
            if isinstance(ev, RealtimeErrorEvent):
                print("  upstream error event:", ev.error.code, ev.error.message[:90])
            if isinstance(ev, RealtimeTranslationSessionClosedEvent):
                break
        print(f"translations (real livetranslate): ok, events after close: {types}")


test_finish_reasons()
asyncio.run(test_realtime_turn_end())
asyncio.run(test_translations())
if UPSTREAM:
    test_upstream_error(UPSTREAM)
if LIVE:
    asyncio.run(test_translations_live(LIVE))
print("ALL OK")
