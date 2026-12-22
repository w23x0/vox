#!/usr/bin/env python3
"""最小的无界面输出插件。仅向本机 OSC 应用交付定稿，预览不进聊天框。"""
import json
import socket
import sys


def osc_string(text):
    data = text.replace("\0", "").encode("utf-8") + b"\0"
    return data + b"\0" * (-len(data) % 4)


def send(op, **data):
    print(json.dumps(dict(op=op, **data)), flush=True)


with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as udp:
    for raw in sys.stdin:
        msg = json.loads(raw)
        if msg["op"] == "start":
            port = int(msg["settings"]["port"])
            if not 0 < port <= 65535:
                raise ValueError("无效端口")
            send("ready")
            wanted = {"language": msg["settings"]["language"]} if msg["settings"].get("language") else {}
            send("subscribe", id="chat", target="游戏里附近的所有人", model=msg["settings"]["model"], **wanted)
        elif msg["op"] == "deliver":
            line = msg["value"]
            if line["role"] == "target" and line["final"] and line["text"].strip():
                packet = osc_string("/chatbox/input") + osc_string(",sTF") + osc_string(line["text"])
                udp.sendto(packet, ("127.0.0.1", port))
