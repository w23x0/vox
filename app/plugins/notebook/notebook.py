#!/usr/bin/env python3
"""一个独立插件。只读写 JSON 行，不依赖 Vox 或其他插件的安装位置。"""
import json
import sys
import uuid


def send(op, **fields):
    print(json.dumps(dict(op=op, **fields), ensure_ascii=False), flush=True)


def open_stream():
    send("open", id="typed", stream=stream, language=settings.get("language", ""),
         session=uuid.uuid4().hex, speaker=settings.get("speaker", ""))


def update():
    while len(lines) > 12:
        del lines[next(iter(lines))]
    send("view", id="book", value={"items": list(lines.values()), "session": stream})


stream, lines = 1, {}
for raw in sys.stdin:
    msg = json.loads(raw)
    op = msg["op"]
    event = msg.get("value") if op == "event" and msg["id"] == "book" else None
    if not isinstance(event, dict):
        event = {}
    if op == "start":
        settings = msg.get("settings", {})
        send("ready")
        open_stream()
        send("subscribe", id="read", model=settings["model"])
    elif isinstance(event.get("write"), str):
        text = event["write"].strip()[:2000]
        if text:
            last = {"role": "target", "id": uuid.uuid4().hex, "text": text,
                    "speaker": settings.get("speaker", ""), "final": True}
            lines["mine", last["role"], last["id"]] = last
            send("data", id="typed", stream=stream, value=last)
    elif event.get("new") is True:
        stream += 1
        lines = {}
        open_stream()
    elif op == "deliver":
        line = msg["value"]
        key = (line["role"], line["id"])
        if ("mine", *key) not in lines:
            lines[msg["stream"], *key] = {**line, "text": line["text"][:2000]}
    elif op == "end":
        lines = {k: v for k, v in lines.items() if k[0] != msg["stream"]}
    else:
        continue
    update()
