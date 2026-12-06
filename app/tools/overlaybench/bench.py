#!/usr/bin/env python3
"""run.sh 的辅助：生成背景图、汇总 CPU 和帧统计、拼截图对照表。"""
import collections
import os
import random
import re
import sys


def background(path):
    # 模拟游戏画面：亮暗交错的色块 + 白色细条，用来看字幕在复杂背景上可不可读
    from PIL import Image, ImageDraw, ImageFilter
    random.seed(1)
    W, H = 1920, 1080
    im = Image.new("RGB", (W, H))
    d = ImageDraw.Draw(im)
    for y in range(H):
        d.line([(0, y), (W, y)], fill=(int(40 + 150 * y / H), int(90 + 80 * (1 - y / H)), int(140 + 60 * y / H)))
    for _ in range(60):
        x, y, r = random.randrange(W), random.randrange(H), random.randrange(40, 260)
        d.ellipse([x - r, y - r, x + r, y + r], fill=tuple(random.randrange(30, 255) for _ in range(3)))
    im = im.filter(ImageFilter.GaussianBlur(6))
    d = ImageDraw.Draw(im)
    for _ in range(25):
        x, y = random.randrange(W), random.randrange(H)
        d.rectangle([x, y, x + random.randrange(80, 400), y + random.randrange(10, 60)], fill=(250, 250, 240))
    im.save(path)


def cpu(d):
    """各进程每秒 CPU。返回 {(pid, 命令): [每秒 %]}。"""
    app = open(os.path.join(d, "pid")).read().strip()
    out = collections.defaultdict(list)
    for line in open(os.path.join(d, "pidstat.txt")):
        p = line.split()
        if len(p) < 10 or p[0].startswith("#"):
            continue
        try:
            out[(p[2], p[-1])].append(float(p[7]))
        except ValueError:
            pass
    return app, out


def busy(v):
    act = [x for x in v if x > 20]  # 有动画的那些秒
    return (sum(act) / len(act) if act else 0), len(act)


def frames(d):
    F = G = O = 0
    R = []
    for line in open(os.path.join(d, "app.log"), errors="replace"):
        m = re.search(r"(\d+) 帧.*?平均 ([\d.]+)ms / p95.*?>33ms (\d+) 次；脚本 平均 ([\d.]+)ms", line)
        if m:
            f = int(m[1])
            F, G, O = F + f, G + f * float(m[2]), O + int(m[3])
            R.append(float(m[4]))
    return (1000 * F / G if G else 0), (100 * O / F if F else 0), (sum(R) / len(R) if R else 0)


def summary(out, presets):
    print(f"{'预设':10} {'悬浮窗WebKit忙时CPU':>18} {'忙的秒数':>8} {'App进程CPU':>10} {'帧率':>6} {'慢帧>33ms':>9} {'脚本/帧':>8}")
    for p in presets:
        d = os.path.join(out, p)
        app, c = cpu(d)
        webs = [v for (pid, cmd), v in c.items() if cmd.startswith("WebKitWebProc")]
        ov = max(webs, key=sum) if webs else []  # 悬浮窗那个页面进程最忙（主窗口在 scratchpad 里不画）
        b, n = busy(ov)
        a = [v for (pid, cmd), v in c.items() if pid == app]
        av = sum(a[0]) / len(a[0]) if a else 0
        fps, slow, js = frames(d)
        print(f"{p:10} {b:17.0f}% {n:8d} {av:9.0f}% {fps:6.1f} {slow:8.0f}% {js:6.2f}ms")


def sheet(out, presets):
    from PIL import Image, ImageDraw, ImageFont
    try:
        font = ImageFont.truetype("/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc", 22)
    except OSError:
        font = ImageFont.load_default()
    for t in (25, 55):
        tiles = []
        for p in presets:
            f = os.path.join(out, p, f"t{t}.png")
            if not os.path.exists(f):
                continue
            im = Image.open(f).convert("RGB")
            dr = ImageDraw.Draw(im)
            dr.rectangle([0, 0, 170, 34], fill=(0, 0, 0))
            dr.text((6, 2), p, font=font, fill=(255, 255, 0))
            tiles.append(im)
        if not tiles:
            continue
        W, H = tiles[0].size
        cols = 3
        s = Image.new("RGB", (W * cols, H * ((len(tiles) + cols - 1) // cols)))
        for i, im in enumerate(tiles):
            s.paste(im, ((i % cols) * W, (i // cols) * H))
        s.save(os.path.join(out, f"sheet-t{t}.png"))


if __name__ == "__main__":
    cmd = sys.argv[1]
    if cmd == "background":
        background(sys.argv[2])
    elif cmd == "summary":
        summary(sys.argv[2], sys.argv[3:])
    elif cmd == "sheet":
        sheet(sys.argv[2], sys.argv[3:])
