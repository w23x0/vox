"""reviserec: 用本地 CPU 模型离线跑一份「会改写」的真实字幕录制（captionfeed jsonl）。

做法（模拟实时，时钟 = 音频位置）：
  - 每条音轨按 CHUNK_MS 切块喂给 Silero VAD；VAD 判定一句话结束 -> 这句 final，换新 id。
  - 说话期间每 ASR_EVERY_MS 把「本句到目前为止的音频」整段重新交给 SenseVoice（非流式）识别，
    结果有变化就发一条 source 快照。上下文变长后模型会改词、改标点、改大小写 -> 真实的改写。
  - 原文每次变化，节流到最多每 MT_EVERY_MS 一次（final 必翻）用 argos-translate 的 CTranslate2 模型重翻整句，
    发 target 快照（ref = 原文 id）。
  - t = 模拟时钟 + 实测的识别/翻译耗时（按单线程排队累计），所以时间是诚实的。
  所有文字都是模型真实输出，脚本只做句读切分（翻译前按 .?!。？！ 分句，同 argos 的做法）和 sentencepiece 还原。

重跑：
  uv venv -p 3.12 venv && uv pip install -p venv/bin/python sherpa-onnx soundfile numpy ctranslate2 sentencepiece
  模型（各放进 MODELS 目录下的子目录）：
    asr/  https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-sense-voice-zh-en-ja-ko-yue-2024-07-17.tar.bz2
    vad/  https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/silero_vad.onnx
    mt/   https://argos-net.com/v1/translate-en_zh-1_9.argosmodel  和  https://argos-net.com/v1/translate-zh_en-1_9.argosmodel （zip，解压）
  音频转 16 kHz 单声道 wav：ffmpeg -i game-night.listen.ogg -ac 1 -ar 16000 listen.wav（speak 同理）
  venv/bin/python -I app/tools/reviserec/reviserec.py MODELS listen.wav speak.wav app/recordings/samples/revise-night.jsonl

（试过 sherpa-onnx 流式 zipformer 双语模型 2023-02-20：partial 只追加，0 次改写，所以换成上面的「VAD + 非流式整句重识别」。）
"""
import datetime
import json
import re
import sys
import time

import ctranslate2
import numpy as np
import sentencepiece as spm
import sherpa_onnx as so
import soundfile as sf

CHUNK_MS = 100
ASR_EVERY_MS = 300
MT_EVERY_MS = 400
SR = 16000

ASR_NAME = "SenseVoice-Small int8（sherpa-onnx-sense-voice-zh-en-ja-ko-yue-2024-07-17）+ Silero VAD"
MT_NAME = "argos-translate 1.9 en→zh / zh→en（CTranslate2，beam 4）"


def load(models):
    d = f"{models}/asr/sherpa-onnx-sense-voice-zh-en-ja-ko-yue-2024-07-17"
    asr = so.OfflineRecognizer.from_sense_voice(
        model=f"{d}/model.int8.onnx", tokens=f"{d}/tokens.txt", num_threads=4, language="auto", use_itn=True)
    mt = {}
    for pair in ("en_zh", "zh_en"):
        md = f"{models}/mt/translate-{pair}-1_9"
        mt[pair] = (ctranslate2.Translator(f"{md}/model", device="cpu", inter_threads=1, intra_threads=4),
                    spm.SentencePieceProcessor(model_file=f"{md}/sentencepiece.model"))
    return asr, mt


def new_vad(models):
    cfg = so.VadModelConfig()
    cfg.silero_vad.model = f"{models}/vad/silero_vad.onnx"
    cfg.silero_vad.threshold = 0.5
    cfg.silero_vad.min_silence_duration = 0.6
    cfg.silero_vad.min_speech_duration = 0.25
    cfg.silero_vad.max_speech_duration = 30
    cfg.sample_rate = SR
    return so.VoiceActivityDetector(cfg, buffer_size_in_seconds=60)


def recognize(asr, samples):
    t0 = time.perf_counter()
    s = asr.create_stream()
    s.accept_waveform(SR, samples)
    asr.decode_stream(s)
    return s.result.text.strip(), (time.perf_counter() - t0) * 1000


SPLIT = re.compile(r"(?<=[.?!。？！])\s*")


def translate(mt, pair, text):
    tr, sp = mt[pair]
    t0 = time.perf_counter()
    parts = [p for p in SPLIT.split(text) if p.strip()]
    out = []
    if parts:
        res = tr.translate_batch([sp.encode(p, out_type=str) for p in parts], beam_size=4)
        out = ["".join(r.hypotheses[0]).replace("▁", " ").strip() for r in res]
    joined = ("" if pair == "en_zh" else " ").join(out)
    return joined, (time.perf_counter() - t0) * 1000


def run_track(stream, wav, pair, models, asr, mt):
    a, sr = sf.read(wav, dtype="float32")
    assert sr == SR, wav
    vad = new_vad(models)
    win = vad.config.silero_vad.window_size
    ev = []  # (t, seq, snapshot)
    seq = [0]

    def emit(t, sid, role, text, final, ref=None):
        s = {"t": int(round(t)), "stream": stream, "id": sid, "role": role}
        if ref:
            s["ref"] = ref
        s.update({"text": text, "final": final})
        ev.append((s["t"], seq[0], s))
        seq[0] += 1

    n = 0
    asr_free = 0.0  # 识别「线程」空闲时刻（模拟时钟，ms）
    mt_free = 0.0
    st = None  # 当前句状态

    def start_sentence():
        nonlocal n
        n += 1
        return {"sid": f"{stream}-s{n}", "tid": f"{stream}-t{n}", "src": "", "tgt": "",
                "last_asr": -1e9, "last_mt": -1e9, "mt_src": "", "src_t": 0}

    def maybe_translate(now, force):
        nonlocal mt_free
        if st["src"] == st["mt_src"] and not force:
            return
        if not force and now - st["last_mt"] < MT_EVERY_MS:
            return
        if not st["src"]:
            return
        begin = max(st["src_t"], mt_free)
        tgt, ms = translate(mt, pair, st["src"])
        mt_free = begin + ms
        st["last_mt"] = now
        st["mt_src"] = st["src"]
        if force or (tgt and tgt != st["tgt"]):
            emit(mt_free, st["tid"], "target", tgt, force, ref=st["sid"])
            st["tgt"] = tgt

    buf = np.zeros(0, np.float32)
    pad = int(0.3 * SR)
    ch = CHUNK_MS * SR // 1000
    vad_fed = 0
    total = len(a) + 2 * SR  # 尾部补 2 s 静音让最后一句结束
    a = np.concatenate([a, np.zeros(2 * SR, np.float32)])
    for i in range(0, total, ch):
        now = (i + ch) * 1000 / SR  # 这一块喂完时的音频位置
        chunk = a[i:i + ch]
        buf = np.concatenate([buf, chunk])
        while vad_fed + win <= i + ch:
            vad.accept_waveform(a[vad_fed:vad_fed + win])
            vad_fed += win
        if st is None and vad.is_speech_detected():
            st = start_sentence()
        # VAD 判定的整句结束 -> final
        while not vad.empty():
            seg = np.array(vad.front.samples, dtype=np.float32)
            vad.pop()
            if st is None:
                st = start_sentence()
            begin = max(now, asr_free)
            text, ms = recognize(asr, seg)
            asr_free = begin + ms
            st["src"], st["src_t"] = text, asr_free
            emit(asr_free, st["sid"], "source", text, True)
            maybe_translate(now, True)
            st = None
            buf = buf[-pad:]
        if st is None:
            buf = buf[-pad:]  # 没在说话：只留一点前导音频
            continue
        if now - st["last_asr"] >= ASR_EVERY_MS and asr_free <= now:
            st["last_asr"] = now
            text, ms = recognize(asr, buf)
            asr_free = now + ms
            if text and text != st["src"]:
                st["src"], st["src_t"] = text, asr_free
                emit(asr_free, st["sid"], "source", text, False)
        maybe_translate(now, False)
    return ev


def main():
    models, listen_wav, speak_wav, out = sys.argv[1:5]
    asr, mt = load(models)
    ev = run_track("listen", listen_wav, "en_zh", models, asr, mt)
    ev += run_track("speak", speak_wav, "zh_en", models, asr, mt)
    ev.sort(key=lambda e: (e[0], e[2]["stream"], e[1]))
    note = (f"离线在 game-night 两条原声上真实跑出来的字幕（不是手写）。识别：{ASR_NAME}，"
            f"音频按 {CHUNK_MS} ms 一块喂入，说话期间每 {ASR_EVERY_MS} ms 把本句已到的音频整段重识别（结果变了才发快照），"
            f"VAD 静音 0.6 s 断句即 final；翻译：{MT_NAME}，原文变化时最多每 {MT_EVERY_MS} ms 重翻整句、final 必翻。"
            f"节奏是模拟实时：t = 音频位置 + 在本机 CPU 上实测的识别/翻译耗时。生成脚本 app/tools/reviserec/reviserec.py。")
    hdr = {"vox": "captions", "v": 1,
           "start": datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z"),
           "streams": [{"id": "listen", "from": "auto", "to": "zh"}, {"id": "speak", "from": "auto", "to": "en"}],
           "audio": [{"file": "game-night.listen.ogg", "stream": "listen", "kind": "input"},
                     {"file": "game-night.speak.ogg", "stream": "speak", "kind": "input"}],
           "note": note}
    with open(out, "w", encoding="utf-8") as f:
        f.write(json.dumps(hdr, ensure_ascii=False) + "\n")
        for _, _, s in ev:
            f.write(json.dumps(s, ensure_ascii=False) + "\n")
    print("wrote", out, len(ev), "snapshots")


if __name__ == "__main__":
    main()
