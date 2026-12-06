"""用官方 openai Python SDK 连 Vox 的 /v1/realtime，打 echo driver 真测。不需要任何厂商密钥。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install "openai[realtime]" numpy
    cat > tenants.json <<'EOF'
    {"tenants":[{"id":"local","profiles":{
      "echo":    {"driver":"echo"},
      "echo16k": {"driver":"echo","config":{"audio":{"codec":"pcm16","rate":16000,"channels":1}}}}}]}
    EOF
    go run ./cmd/vox -addr 127.0.0.1:18080 -config tenants.json -token-file ./token &
运行：
    venv/bin/python -I gateway/compatgw/testdata/realtime_sdk.py http://127.0.0.1:18080/v1 "$(cat token)"

echo 把输入原样送回：文本条目回成文本增量，音频回成音频增量；echo16k 声明 16 kHz，
音频往返要经过网关两次重采样（24k→16k→24k）。echo 回完一句文本就发 turn_end，response 立即结束；
音频没有断句信息，response 在模型安静约 1 秒后结束（网关的兜底）。
"""

import asyncio
import base64
import sys

import numpy as np
from openai import AsyncOpenAI, AuthenticationError
from openai.types.realtime import (
    RealtimeErrorEvent,
    ResponseAudioDeltaEvent,
    ResponseDoneEvent,
    ResponseTextDeltaEvent,
    SessionCreatedEvent,
)

BASE, TOKEN = sys.argv[1], sys.argv[2]
RATE = 24000


def client(key=TOKEN):
    return AsyncOpenAI(base_url=BASE, api_key=key)


def tone(seconds):
    t = np.arange(int(RATE * seconds)) / RATE
    return (8000 * np.sin(2 * np.pi * 440 * t)).astype("<i2").tobytes()


async def collect(conn):
    """读事件直到 response.done，返回 (事件列表, 文本, 音频字节)。"""
    events, text, audio = [], "", b""
    async for ev in conn:
        events.append(ev)
        if isinstance(ev, ResponseTextDeltaEvent):
            text += ev.delta
        elif ev.type == "response.output_audio_transcript.delta":
            text += ev.delta
        elif isinstance(ev, ResponseAudioDeltaEvent):
            audio += base64.b64decode(ev.delta)
        elif isinstance(ev, RealtimeErrorEvent):
            raise AssertionError(f"unexpected error event: {ev.error}")
        if isinstance(ev, ResponseDoneEvent):
            return events, text, audio
    raise AssertionError("connection closed before response.done")


def best_corr(a, b):
    a = np.frombuffer(a, "<i2").astype(float)
    b = np.frombuffer(b, "<i2").astype(float)
    best = 0.0
    for lag in range(400):
        x, y = a[2000 : len(a) - 2000], b[2000 + lag : len(a) - 2000 + lag]
        n = min(len(x), len(y))
        c = np.dot(x[:n], y[:n]) / np.sqrt(np.dot(x[:n], x[:n]) * np.dot(y[:n], y[:n]))
        best = max(best, c)
    return best


async def test_text():
    async with client().realtime.connect(model="echo") as conn:
        first = await conn.recv()
        assert isinstance(first, SessionCreatedEvent), first
        await conn.session.update(session={"type": "realtime", "output_modalities": ["text"]})
        ev = await conn.recv()
        assert ev.type == "session.updated" and ev.session.output_modalities == ["text"], ev
        await conn.conversation.item.create(
            item={"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello vox"}]}
        )
        await conn.response.create()
        events, text, _ = await collect(conn)
        done = events[-1].response
        assert text == "hello vox", text
        assert done.status == "completed" and done.output[0].content[0].text == "hello vox", done
        print("text: ok", [e.type for e in events if e.type.startswith("response.")])


async def test_audio_server_vad():
    async with client().realtime.connect(model="echo16k") as conn:
        await conn.recv()  # session.created
        sent = tone(1.0)
        for off in range(0, len(sent), 4800):  # 100 ms 一块
            await conn.input_audio_buffer.append(audio=base64.b64encode(sent[off : off + 4800]).decode())
        events, transcript, got = await collect(conn)
        corr = best_corr(sent, got)
        assert abs(len(sent) - len(got)) <= RATE // 50 * 2, (len(sent), len(got))
        assert corr > 0.99, corr
        assert events[-1].response.output[0].content[0].type == "output_audio"
        print(f"audio (server_vad, 24k→16k→24k): ok, {len(got)} bytes back, corr={corr:.4f}")


async def test_audio_manual():
    async with client().realtime.connect(model="echo") as conn:
        await conn.recv()
        await conn.session.update(session={"type": "realtime", "audio": {"input": {"turn_detection": None}}})
        await conn.recv()
        sent = tone(0.5)
        await conn.input_audio_buffer.append(audio=base64.b64encode(sent).decode())
        await conn.input_audio_buffer.commit()
        ev = await conn.recv()
        assert ev.type == "input_audio_buffer.committed", ev
        await conn.response.create()
        _, _, got = await collect(conn)
        assert got == sent, (len(got), len(sent))
        print("audio (manual commit, 24k): ok, byte-identical")


async def test_auth_failure():
    try:
        async with client("wrong-token").realtime.connect(model="echo") as conn:
            await conn.recv()
    except Exception as e:  # websockets 握手失败：InvalidStatus，带 HTTP 401
        status = getattr(getattr(e, "response", None), "status_code", None)
        assert status == 401, repr(e)
        body = e.response.body.decode()
        assert "invalid_api_key" in body, body
        print("auth failure: ok, handshake rejected with 401", type(e).__name__)
        return
    raise AssertionError("connected with a wrong token")


async def test_unsupported():
    async with client().realtime.connect(model="echo") as conn:
        await conn.recv()
        await conn.send({"type": "conversation.item.delete", "item_id": "item_x", "event_id": "ev1"})
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.code == "unsupported_event" and ev.error.event_id == "ev1", ev
        await conn.session.update(session={"type": "realtime", "tools": [{"type": "function", "name": "f", "parameters": {}}]})
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.code == "unsupported_parameter", ev
        await conn.response.create(response={"instructions": "be terse"})
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.param == "response", ev
        print("unsupported event / params: ok ->", ev.error.message[:80], "...")


async def main():
    for t in (test_text, test_audio_server_vad, test_audio_manual, test_auth_failure, test_unsupported):
        await t()
    print("ALL OK")


asyncio.run(main())
