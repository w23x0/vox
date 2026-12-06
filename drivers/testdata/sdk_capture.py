"""把官方 SDK 指向本地假服务器，录下它真正发出的握手和消息，给 Go 测试做对照。不需要任何厂商密钥。

我们没有 OpenAI / Google 的密钥，driver 没法真调用验证（见 docs/ROADMAP.md「没有密钥的厂商怎么验证」）。
这里录下的是厂商自己发布的 SDK 的行为：URL、查询参数、鉴权头、每条客户端消息的 JSON。
drivers/openai 和 drivers/gemini 的测试让我们的 driver 连同样的假服务器，逐项和这些录音比对。

假服务器回给 SDK 的服务端事件只为让 SDK 走完流程，全部抄自官方文档样例（出处写在每条旁边），
不是我们编的格式。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install "openai[realtime]==3.65.0" "google-genai==3.7.0"
运行（在仓库根目录）：
    venv/bin/python -I drivers/testdata/sdk_capture.py
输出：
    drivers/openai/testdata/sdk_translation.json   openai-python  client.realtime.translations.connect
    drivers/openai/testdata/sdk_realtime.json      openai-python  client.realtime.connect
    drivers/gemini/testdata/sdk_live.json          google-genai   client.aio.live.connect（对话模型）
    drivers/gemini/testdata/sdk_translate.json     google-genai   client.aio.live.connect（translation_config）

录下的鉴权头里是假密钥（下面的 FAKE_*），不是任何真密钥。SDK 版本号和每个连接的
User-Agent / X-Stainless-* 这类遥测头也录下来，Go 测试不比对它们。
"""

import asyncio
import base64
import json
import os
import ssl
import subprocess
import sys
import tempfile

import websockets
from websockets.asyncio.server import serve

import openai
from openai import AsyncOpenAI
from google import genai
from google.genai import types

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
FAKE_OPENAI_KEY = "sk-vox-capture-not-a-real-key"
FAKE_GEMINI_KEY = "vox-capture-not-a-real-key"

# 200 ms 静音：OpenAI 24 kHz（文档建议按 200 ms 一块送），Gemini 16 kHz（文档建议 100 ms，这里取同样字节数无所谓）
PCM_24K_200MS = b"\x00\x00" * 4800
PCM_16K_100MS = b"\x00\x00" * 1600

# —— 回给 SDK 的服务端事件（出处见注释）——

# https://developers.openai.com/api/reference/resources/realtime/translation-server-events.md  session.created / session.updated / session.closed 的 Example
OAI_TR_CREATED = {"type": "session.created", "event_id": "event_123", "session": {"id": "sess_123", "type": "translation", "model": "gpt-realtime-translate", "expires_at": 1714857600, "audio": {"input": {"transcription": {"model": "gpt-realtime-whisper", "language": "en"}, "noise_reduction": {"type": "near_field"}}, "output": {"language": "fr"}}}}
OAI_TR_UPDATED = {"type": "session.updated", "event_id": "event_124", "session": {"id": "sess_123", "type": "translation", "model": "gpt-realtime-translate", "expires_at": 1714857600, "audio": {"input": {"transcription": {"model": "gpt-realtime-whisper", "language": "en"}, "noise_reduction": {"type": "near_field"}}, "output": {"language": "es"}}}}
OAI_TR_CLOSED = {"event_id": "event_987", "type": "session.closed"}

# https://developers.openai.com/api/reference/resources/realtime/server-events.md  session.updated 的 Example（删掉了 tools / instructions 长文本，SDK 只看 type）
OAI_RT_SESSION = {"type": "realtime", "object": "realtime.session", "id": "sess_C9G8l3zp50uFv4qgxfJ8o", "model": "gpt-realtime-2025-08-28", "output_modalities": ["audio"], "instructions": "", "tools": [], "tool_choice": "auto", "max_output_tokens": "inf", "tracing": None, "prompt": None, "expires_at": 1756324832, "audio": {"input": {"format": {"type": "audio/pcm", "rate": 24000}, "transcription": None, "noise_reduction": None, "turn_detection": {"type": "server_vad", "threshold": 0.5, "prefix_padding_ms": 300, "silence_duration_ms": 200, "idle_timeout_ms": None, "create_response": True, "interrupt_response": True}}, "output": {"format": {"type": "audio/pcm", "rate": 24000}, "voice": "marin", "speed": 1}}, "include": None}

# google-genai 3.7.0 tests/live/test_live.py 里的 setupComplete 回包
GEMINI_SETUP_COMPLETE = {"setupComplete": {"sessionId": "test_session_id"}}


class Recorder:
    def __init__(self, reply):
        self.reply = reply  # (收到的消息 dict) -> 要回的事件列表
        self.handshake = None
        self.messages = []
        self.greeting = []  # 连上就发的事件

    async def handler(self, ws):
        req = ws.request
        self.handshake = {
            "path": req.path,
            "headers": {k.lower(): v for k, v in req.headers.raw_items()},
        }
        for ev in self.greeting:
            await ws.send(json.dumps(ev))
        try:
            async for raw in ws:
                msg = json.loads(raw)
                self.messages.append(msg)
                for ev in self.reply(msg):
                    await ws.send(json.dumps(ev))
        except websockets.ConnectionClosed:
            pass

    def dump(self, path, sdk, note):
        out = {"sdk": sdk, "note": note, "handshake": self.handshake, "messages": self.messages}
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            json.dump(out, f, ensure_ascii=False, indent=2)
            f.write("\n")
        print("wrote", os.path.relpath(path, ROOT))


async def with_server(rec, fn, tls=None):
    async with serve(rec.handler, "127.0.0.1", 0, ssl=tls) as srv:
        port = srv.sockets[0].getsockname()[1]
        await fn(port)


def self_signed():
    """google-genai 把 base_url 的协议一律换成 wss，所以 Gemini 的假服务器得说 TLS：临时签一张只认 127.0.0.1 的证书。
    返回 (服务端 SSLContext, 只信任这张证书的客户端 SSLContext)。"""
    d = tempfile.mkdtemp(prefix="vox-capture-")
    cert, key = os.path.join(d, "cert.pem"), os.path.join(d, "key.pem")
    subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes",
                    "-keyout", key, "-out", cert, "-days", "1", "-subj", "/CN=127.0.0.1",
                    "-addext", "subjectAltName=IP:127.0.0.1"], check=True, capture_output=True)
    srv = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    srv.load_cert_chain(cert, key)
    cli = ssl.create_default_context(cafile=cert)
    return srv, cli


def b64(b):
    return base64.b64encode(b).decode()


async def openai_translation():
    def reply(msg):
        t = msg.get("type")
        if t == "session.update":
            return [OAI_TR_UPDATED]
        if t == "session.close":
            return [OAI_TR_CLOSED]
        return []

    rec = Recorder(reply)
    rec.greeting = [OAI_TR_CREATED]

    async def run(port):
        client = AsyncOpenAI(api_key=FAKE_OPENAI_KEY, base_url=f"http://127.0.0.1:{port}/v1")
        async with client.realtime.translations.connect(model="gpt-realtime-translate") as conn:
            # 消息体照抄官方指南 / 参考文档的例子：
            # https://developers.openai.com/api/docs/guides/realtime-translation.md（Configure / Append / Close）
            # https://developers.openai.com/api/reference/resources/realtime/translation-client-events.md（session.update Example）
            await conn.send({"type": "session.update", "session": {"audio": {"input": {"transcription": {"model": "gpt-realtime-whisper"}}, "output": {"language": "es"}}}})
            await conn.send({"type": "session.input_audio_buffer.append", "audio": b64(PCM_24K_200MS)})
            await conn.send({"type": "session.close"})
            async for ev in conn:
                if ev.type == "session.closed":
                    break

    await with_server(rec, run)
    rec.dump(os.path.join(ROOT, "drivers/openai/testdata/sdk_translation.json"), f"openai-python {openai.__version__}",
             "client.realtime.translations.connect(model='gpt-realtime-translate')；消息体照抄官方文档例子，SDK 原样序列化")


async def openai_realtime():
    def reply(msg):
        if msg.get("type") == "session.update":
            return [{"type": "session.updated", "event_id": "event_2", "session": OAI_RT_SESSION}]
        return []

    rec = Recorder(reply)
    rec.greeting = [{"type": "session.created", "event_id": "event_1", "session": OAI_RT_SESSION}]

    async def run(port):
        client = AsyncOpenAI(api_key=FAKE_OPENAI_KEY, base_url=f"http://127.0.0.1:{port}/v1")
        async with client.realtime.connect(model="gpt-realtime-2") as conn:
            # 用 SDK 的类型化方法发，让 SDK 自己决定字段形状。
            await conn.session.update(session={
                "type": "realtime",
                "output_modalities": ["audio"],
                "audio": {
                    "input": {"format": {"type": "audio/pcm", "rate": 24000}, "transcription": {"model": "gpt-4o-mini-transcribe", "language": "en"}, "turn_detection": {"type": "server_vad"}},
                    "output": {"format": {"type": "audio/pcm", "rate": 24000}, "voice": "marin"},
                },
            })
            async for ev in conn:
                if ev.type == "session.updated":
                    break
            await conn.input_audio_buffer.append(audio=b64(PCM_24K_200MS))
            await conn.conversation.item.create(item={"type": "message", "role": "system", "content": [{"type": "input_text", "text": "be brief"}]})
            await conn.conversation.item.create(item={"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]})
            await conn.response.create()
            await conn.response.cancel()
            await asyncio.sleep(0.2)

    await with_server(rec, run)
    rec.dump(os.path.join(ROOT, "drivers/openai/testdata/sdk_realtime.json"), f"openai-python {openai.__version__}",
             "client.realtime.connect(model='gpt-realtime-2')；session.update / append / item.create / response.create / response.cancel 都用 SDK 的类型化方法")


def gemini_reply(msg):
    if "setup" in msg:
        return [GEMINI_SETUP_COMPLETE]
    return []


def gemini_client(port, cli_ssl):
    return genai.Client(api_key=FAKE_GEMINI_KEY, http_options={
        "base_url": f"https://127.0.0.1:{port}", "api_version": "v1beta", "async_client_args": {"ssl": cli_ssl}})


async def gemini_live():
    rec = Recorder(gemini_reply)
    srv_ssl, cli_ssl = self_signed()

    async def run(port):
        client = gemini_client(port, cli_ssl)
        config = types.LiveConnectConfig(
            response_modalities=["AUDIO"],
            speech_config=types.SpeechConfig(voice_config=types.VoiceConfig(prebuilt_voice_config=types.PrebuiltVoiceConfig(voice_name="Kore"))),
            system_instruction="be brief",
            input_audio_transcription=types.AudioTranscriptionConfig(),
            output_audio_transcription=types.AudioTranscriptionConfig(),
        )
        async with client.aio.live.connect(model="gemini-3.1-flash-live-preview", config=config) as session:
            await session.send_realtime_input(audio=types.Blob(data=PCM_16K_100MS, mime_type="audio/pcm;rate=16000"))
            await session.send_realtime_input(text="hello")
            await session.send_client_content(turns=types.Content(role="model", parts=[types.Part(text="hi there")]), turn_complete=False)
            await session.send_realtime_input(audio_stream_end=True)
            await asyncio.sleep(0.2)

    await with_server(rec, run, srv_ssl)
    rec.dump(os.path.join(ROOT, "drivers/gemini/testdata/sdk_live.json"), f"google-genai {genai.__version__}",
             "client.aio.live.connect(model='gemini-3.1-flash-live-preview', config=音频输出+音色+系统提示+双向转写)；send_realtime_input(audio/text/audio_stream_end)、send_client_content(model 角色)")


async def gemini_translate():
    rec = Recorder(gemini_reply)
    srv_ssl, cli_ssl = self_signed()

    async def run(port):
        client = gemini_client(port, cli_ssl)
        # 照抄 https://ai.google.dev/gemini-api/docs/live-api/live-translate.md 的 Python 例子
        config = types.LiveConnectConfig(
            response_modalities=["AUDIO"],
            input_audio_transcription=types.AudioTranscriptionConfig(),
            output_audio_transcription=types.AudioTranscriptionConfig(),
            translation_config=types.TranslationConfig(target_language_code="pl", echo_target_language=True),
        )
        async with client.aio.live.connect(model="gemini-4-live-translate", config=config) as session:
            await session.send_realtime_input(audio=types.Blob(data=PCM_16K_100MS, mime_type="audio/pcm;rate=16000"))
            await session.send_realtime_input(audio_stream_end=True)
            await asyncio.sleep(0.2)

    await with_server(rec, run, srv_ssl)
    rec.dump(os.path.join(ROOT, "drivers/gemini/testdata/sdk_translate.json"), f"google-genai {genai.__version__}",
             "client.aio.live.connect(model='gemini-4-live-translate', config=官方 live-translate 文档的 Python 例子)")


async def main():
    for env in ("OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENAI_BASE_URL"):
        os.environ.pop(env, None)  # 只用上面的假密钥和本地地址
    await openai_translation()
    await openai_realtime()
    await gemini_live()
    await gemini_translate()


if __name__ == "__main__":
    sys.exit(asyncio.run(main()))
