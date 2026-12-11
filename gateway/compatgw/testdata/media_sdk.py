"""用官方 openai Python SDK 打 Vox 的 /v1/audio/transcriptions、/v1/audio/speech、/v1/images/generations 和
/v1/models 的 description / kinds，profile 全是 echo（asr / tts / image 模式），不需要任何厂商密钥。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install openai
    cat > tenants.json <<'EOF'
    {"tenants":[{"id":"local","profiles":{
     "asr":{"driver":"echo","config":{"asr":true}},
     "tts":{"driver":"echo","config":{"tts":true}},
     "img":{"driver":"echo","config":{"image":true}}}}]}
    EOF
    go run ./cmd/vox -addr 127.0.0.1:18080 -config tenants.json -token-file ./token &
运行：
    venv/bin/python -I gateway/compatgw/testdata/media_sdk.py http://127.0.0.1:18080/v1 "$(cat token)"

这里验的是官方 SDK 发出的请求（multipart 的 file / keywords[]、JSON 体）Vox 认得，Vox 回的响应 SDK 解析得了
（Transcription 带 usage、音频字节、ImagesResponse），以及不支持的参数回的 400 被 SDK 抛成 BadRequestError。
echo 不识别、不合成、不画画：「识别结果」是音频时长，「语音」是每字 20 ms 的提示音，「图」是纯色图。
2026-12-11 用 openai 3.66.0 跑过，全部断言通过。
"""

import base64
import io
import math
import struct
import sys
import wave

import openai
from openai import OpenAI

BASE, TOKEN = sys.argv[1], sys.argv[2]
client = OpenAI(base_url=BASE, api_key=TOKEN)


def wav_bytes(seconds, rate=44100, channels=2):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(channels)
        w.setsampwidth(2)
        w.setframerate(rate)
        n = int(rate * seconds)
        w.writeframes(b"".join(struct.pack("<h", int(8000 * math.sin(2 * math.pi * 440 * i / rate))) * channels for i in range(n)))
    return buf.getvalue()


def expect_400(fn, needle):
    try:
        fn()
    except openai.BadRequestError as e:
        assert needle in str(e), e
        return
    raise AssertionError(f"expected 400 containing {needle!r}")


# ---------- 转写 ----------
tr = client.audio.transcriptions.create(model="asr", file=("clip.wav", wav_bytes(1.5)), language="fr")
assert tr.text == "audio 1.5s", tr
assert tr.usage is not None and tr.usage.type == "duration" and tr.usage.seconds == 1.5, tr.usage
text = client.audio.transcriptions.create(model="asr", file=("clip.wav", wav_bytes(0.5)), response_format="text")
assert text == "audio 0.5s", repr(text)
expect_400(lambda: client.audio.transcriptions.create(model="asr", file=("a.mp3", b"ID3\x04 not really mp3")), "not a WAV file")
expect_400(lambda: client.audio.transcriptions.create(model="asr", file=("a.wav", wav_bytes(0.2)), prompt="hi"), "prompt")
expect_400(lambda: client.audio.transcriptions.create(model="asr", file=("a.wav", wav_bytes(0.2)), keywords=["Vox"]), "vocabulary")
expect_400(lambda: client.audio.transcriptions.create(model="asr", file=("a.wav", wav_bytes(0.2)), response_format="srt"), "srt")
print("transcriptions: ok")

# ---------- 合成语音 ----------
audio = client.audio.speech.create(model="tts", input="你好", voice="alloy", response_format="wav")
with wave.open(io.BytesIO(audio.content)) as w:
    assert w.getframerate() == 24000 and w.getnchannels() == 1 and w.getnframes() == 960, (w.getframerate(), w.getnframes())
pcm = client.audio.speech.create(model="tts", input="hi!", voice={"id": "v1"}, response_format="pcm")
assert len(pcm.content) == 3 * 480 * 2, len(pcm.content)
with client.audio.speech.with_streaming_response.create(model="tts", input="abc", voice="alloy", response_format="wav") as r:
    assert r.headers["content-type"] == "audio/wav"
    assert len(b"".join(r.iter_bytes())) == 44 + 3 * 480 * 2
expect_400(lambda: client.audio.speech.create(model="tts", input="x", voice="alloy"), "response_format is required")
expect_400(lambda: client.audio.speech.create(model="tts", input="x", voice="alloy", response_format="mp3"), "mp3")
expect_400(lambda: client.audio.speech.create(model="tts", input="x", voice="alloy", response_format="wav", speed=1.5), "speed")
print("speech: ok")

# ---------- 生图 ----------
img = client.images.generate(model="img", prompt="a cat", n=2, size="32x16", response_format="b64_json")
assert len(img.data) == 2 and img.output_format == "png", img
assert base64.b64decode(img.data[0].b64_json)[:8] == b"\x89PNG\r\n\x1a\n"
img = client.images.generate(model="img", prompt="a cat", output_format="jpeg")
assert img.output_format == "jpeg" and base64.b64decode(img.data[0].b64_json)[:2] == b"\xff\xd8", img.output_format
expect_400(lambda: client.images.generate(model="img", prompt="x", response_format="url"), "url")
expect_400(lambda: client.images.generate(model="img", prompt="x", quality="high"), "quality")
print("images: ok")

# ---------- /v1/models ----------
models = {m.id: m for m in client.models.list()}
assert models["tts"].model_extra["output_kinds"] == ["audio"], models["tts"]
assert models["img"].model_extra["output_kinds"] == ["image"], models["img"]
assert "假合成语音" in models["tts"].model_extra["description"], models["tts"]
print("models: ok")
