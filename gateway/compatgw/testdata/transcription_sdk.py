"""用官方 openai Python SDK 连 Vox 的转写会话（/v1/realtime?intent=transcription），打 echo 的 asr 模式真测。不需要任何厂商密钥。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install "openai[realtime]" numpy
    cat > tenants.json <<'EOF'
    {"tenants":[{"id":"local","profiles":{"asr":{"driver":"echo","config":{"asr":true}}}}]}
    EOF
    go run ./cmd/vox -addr 127.0.0.1:18080 -config tenants.json -token-file ./token &
运行：
    venv/bin/python -I gateway/compatgw/testdata/transcription_sdk.py http://127.0.0.1:18080/v1 "$(cat token)"

echo 的 asr 模式不识别，只把收到的音频时长当「文字」（16 kHz，网关要从 24 kHz 重采样）：
Duplex 每满 1 秒定稿一句，快照是 "0.2s 0.4s …"；Unary 整段回 "audio 0.5s"。
这里验的是官方 SDK 能连上、能解析我们发的每个事件（session.created 的 transcription 会话、committed、
条目、delta、带 usage 的 completed），以及两种断句模式和模型的两种指定方式。
"""

import asyncio
import base64
import sys

import numpy as np
from openai import AsyncOpenAI
from openai.types.realtime import (
    ConversationItemInputAudioTranscriptionCompletedEvent,
    ConversationItemInputAudioTranscriptionDeltaEvent,
    InputAudioBufferCommittedEvent,
    RealtimeErrorEvent,
    RealtimeTranscriptionSessionCreateRequest,
    SessionCreatedEvent,
    SessionUpdatedEvent,
)

BASE, TOKEN = sys.argv[1], sys.argv[2]
RATE = 24000


def tone(seconds):
    t = np.arange(int(RATE * seconds)) / RATE
    return (8000 * np.sin(2 * np.pi * 440 * t)).astype("<i2").tobytes()


def b64(pcm):
    return base64.b64encode(pcm).decode()


async def until_completed(conn):
    """读事件直到一个 completed，返回 (事件列表, completed)。遇到 error 直接失败。"""
    events = []
    async for ev in conn:
        events.append(ev)
        if isinstance(ev, RealtimeErrorEvent):
            raise AssertionError(f"unexpected error event: {ev.error}")
        if isinstance(ev, ConversationItemInputAudioTranscriptionCompletedEvent):
            return events, ev
    raise AssertionError("connection closed before completed")


async def vad():
    """?model= 指定模型，默认 server_vad：边推边出结果。"""
    client = AsyncOpenAI(base_url=BASE, api_key=TOKEN)
    async with client.realtime.connect(model="asr", extra_query={"intent": "transcription"}) as conn:
        ev = await conn.recv()
        assert isinstance(ev, SessionCreatedEvent), ev
        assert isinstance(ev.session, RealtimeTranscriptionSessionCreateRequest), ev.session
        assert ev.session.audio.input.turn_detection.type == "server_vad", ev.session
        await conn.session.update(session={"type": "transcription", "audio": {"input": {"transcription": {"model": "asr", "language": "zh"}}}})
        ev = await conn.recv()
        assert isinstance(ev, SessionUpdatedEvent) and ev.session.audio.input.transcription.language == "zh", ev

        pcm = tone(1.5)
        for off in range(0, len(pcm), 9600):  # 200 ms 一段
            await conn.input_audio_buffer.append(audio=b64(pcm[off : off + 9600]))
        events, done = await until_completed(conn)
        committed = [e for e in events if isinstance(e, InputAudioBufferCommittedEvent)]
        deltas = "".join(e.delta for e in events if isinstance(e, ConversationItemInputAudioTranscriptionDeltaEvent))
        assert committed and committed[0].item_id == done.item_id, events
        assert deltas == done.transcript and done.transcript.endswith("1.0s"), (deltas, done.transcript)
        assert done.usage.type == "duration" and done.usage.seconds > 0.9, done.usage
        print(f"vad: ok, {len(events)} events, transcript {done.transcript!r}, usage {done.usage.seconds:.2f}s")


async def manual():
    """不带 ?model=，session.update 选模型并关掉 VAD：append + commit 一段出一段。"""
    client = AsyncOpenAI(base_url=BASE, api_key=TOKEN)
    async with client.realtime.connect(extra_query={"intent": "transcription"}) as conn:
        ev = await conn.recv()
        assert isinstance(ev, SessionCreatedEvent) and ev.session.audio.input.transcription.model is None, ev
        await conn.input_audio_buffer.append(audio=b64(tone(0.1)))
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.code == "missing_model", ev

        await conn.session.update(
            session={"type": "transcription", "audio": {"input": {"transcription": {"model": "asr"}, "turn_detection": None}}}
        )
        ev = await conn.recv()
        assert isinstance(ev, SessionUpdatedEvent) and ev.session.audio.input.turn_detection is None, ev
        for i in range(2):
            await conn.input_audio_buffer.append(audio=b64(tone(0.5)))
            await conn.input_audio_buffer.commit()
            events, done = await until_completed(conn)
            assert isinstance(events[0], InputAudioBufferCommittedEvent) and events[0].item_id == done.item_id, events
            assert done.transcript == "audio 0.5s", done.transcript
            assert done.usage.type == "duration" and abs(done.usage.seconds - 0.5) < 0.01, done.usage
        print(f"manual: ok, transcript {done.transcript!r}, usage {done.usage.seconds:.2f}s")

        # 不支持的事件 / 参数回 error，SDK 能解析。
        await conn.response.create()
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.code == "unsupported_event", ev
        await conn.session.update(session={"type": "transcription", "audio": {"input": {"transcription": {"prompt": "tech"}}}})
        ev = await conn.recv()
        assert isinstance(ev, RealtimeErrorEvent) and ev.error.param == "session.audio.input.transcription", ev
        print("rejects: ok")


async def main():
    await vad()
    await manual()
    print("all ok")


asyncio.run(main())
