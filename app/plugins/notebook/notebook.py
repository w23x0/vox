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


def page():
    rows = [{"label": c.get("speaker") or "字幕", "text": c["text"] + ("" if c["final"] else " …")}
            for c in reversed(list(lines.values()))]
    if last and ("target", last["id"]) not in lines:
        rows.insert(0, {"label": "我的发言", "text": last["text"]})
    send("page", page={
        "title": "字幕便笺",
        "detail": "输入后按回车发布一句字幕。可以在「去向」选择这句话发到哪里。",
        "rows": rows,
        "actions": [{"id": "write", "label": "发布", "input": "输入想说的话"},
                    {"id": "new", "label": "新会话"}],
    })


stream, lines, last = 1, {}, ""
for raw in sys.stdin:
    msg = json.loads(raw)
    op = msg["op"]
    if op == "start":
        settings = msg.get("settings", {})
        send("ready")
        open_stream()
        send("subscribe", id="read")
    elif op == "action" and msg["id"] == "write":
        text = msg["value"].strip()[:2000]
        if text:
            last = {"role": "target", "id": uuid.uuid4().hex, "text": text,
                    "speaker": settings.get("speaker", ""), "final": True}
            send("data", id="typed", stream=stream, value=last)
    elif op == "action" and msg["id"] == "new":
        stream += 1
        lines, last = {}, ""
        open_stream()
    elif op == "deliver":
        line = msg["value"]
        lines[line["role"], line["id"]] = {**line, "text": line["text"][:2000]}
        while len(lines) > 12:
            del lines[next(iter(lines))]
    elif op == "end":
        lines = {}
    else:
        continue
    page()
