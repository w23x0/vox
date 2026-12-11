import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { CaptionScreen, parseRecording, withPreset, type Preset, type Recording, type Style } from "../src/caption";

// 字幕观看平台：同一份录制，各个显示预设（captionstyle.Presets）并排同步回放；每个预设打分、写备注，自动存到本地文件。
// 画面用的是和悬浮窗同一个显示引擎（src/caption），外观取默认样式。
// 页面由 voxview（app/cmd/voxview）在 127.0.0.1 上提供，录制和音频都只在本机读取。

type Track = { label: string; url: string; on: boolean };
type Loaded = { name: string; rec: Recording; tracks: Track[] };
type Rating = { rating: number; note: string };
type Ratings = { general: string; variants: Record<string, Rating> };

const ROUND = "presets"; // 打分存到 ratings/presets.json（第一轮变体的打分在 round-1.json）
const CANVAS_W = 1920;
const CANVAS_H = 1080;

const BACKGROUNDS: Record<string, string> = {
  暗场景: "radial-gradient(ellipse at 30% 20%, #3a4b6b 0%, #141a26 55%, #07090d 100%)",
  亮场景: "linear-gradient(180deg, #8ec5ff 0%, #e4f1ff 55%, #a3c77a 56%, #6d9a4a 100%)",
  杂乱: "repeating-linear-gradient(45deg, #efe6cf 0 26px, #2c2c2c 26px 40px, #c0392b 40px 52px, #f5f5f5 52px 80px)",
  棋盘格: "repeating-conic-gradient(#777 0 25%, #999 0 50%) 0 0 / 48px 48px",
};
const SPEEDS = [0.25, 0.5, 0.75, 1, 1.25, 1.5, 2];
const fmt = (ms: number) => {
  const s = Math.max(0, ms) / 1000;
  return `${Math.floor(s / 60)}:${(s % 60).toFixed(1).padStart(4, "0")}`;
};
const trackLabel = (kind: string, stream?: string) =>
  `${kind === "tts" ? "声音输出" : "原声"}${stream ? ` · ${stream === "listen" ? "别人说的" : stream === "speak" ? "我说的" : stream}` : ""}`;
const LS_KEY = `vox-viewer-ratings-${ROUND}`;

export default function App() {
  const [style, setStyle] = useState<Style | null>(null);
  const [presets, setPresets] = useState<Preset[]>([]);
  const [list, setList] = useState<string[]>([]);
  const [loaded, setLoaded] = useState<Loaded | null>(null);
  const [err, setErr] = useState("");
  const [now, setNow] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [rate, setRate] = useState(1);
  const [loop, setLoop] = useState<{ on: boolean; a: number; b: number | null }>({ on: true, a: 0, b: null });
  const [bg, setBg] = useState("暗场景");
  const [cols, setCols] = useState(2);
  const [focus, setFocus] = useState<string | null>(null);
  const [ratings, setRatings] = useState<Ratings>({ general: "", variants: {} });
  const [saveMsg, setSaveMsg] = useState("");
  const watched = useRef(new Set<string>());

  // —— 载入 ——
  useEffect(() => {
    fetch("api/style").then((r) => r.json()).then(setStyle, () => setErr("读不到默认字幕样式（需要通过 voxview 打开）"));
    fetch("api/presets").then((r) => r.json()).then(setPresets, () => {});
    fetch("api/recordings").then((r) => r.json()).then((l: string[]) => {
      setList(l);
      if (l.length) openRemote(l[0]);
    }, () => {});
    fetch(`api/ratings/${ROUND}`)
      .then((r) => (r.ok ? r.json() : null))
      .then((d) => d && setRatings({ general: d.general ?? "", variants: Object.fromEntries((d.variants ?? []).map((v: Rating & { id: string }) => [v.id, { rating: v.rating, note: v.note }])) }))
      .catch(() => {
        try {
          const s = localStorage.getItem(LS_KEY);
          if (s) setRatings(JSON.parse(s));
        } catch {}
      });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const openRemote = async (path: string) => {
    try {
      const text = await (await fetch(`rec/${path}`)).text();
      const rec = parseRecording(text);
      const dir = path.includes("/") ? path.slice(0, path.lastIndexOf("/") + 1) : "";
      const tracks = (rec.header.audio ?? []).map((a) => ({ label: trackLabel(a.kind, a.stream), url: `rec/${dir}${a.file}`, on: a.kind === "input" }));
      load({ name: path, rec, tracks });
    } catch (e) {
      setErr(`${path}: ${e}`);
    }
  };

  // 拖进本地文件：一个 .jsonl 加上它引用的音频（按文件名匹配），只在浏览器里读，不上传。
  const onDrop = async (files: FileList) => {
    const all = [...files];
    const j = all.find((f) => f.name.endsWith(".jsonl"));
    if (!j) return setErr("拖进来的文件里没有 .jsonl");
    try {
      const rec = parseRecording(await j.text());
      const tracks = (rec.header.audio ?? []).flatMap((a) => {
        const f = all.find((x) => x.name === a.file.split("/").pop());
        return f ? [{ label: trackLabel(a.kind, a.stream), url: URL.createObjectURL(f), on: a.kind === "input" }] : [];
      });
      load({ name: j.name, rec, tracks });
    } catch (e) {
      setErr(`${j.name}: ${e}`);
    }
  };

  // —— 时钟与音频 ——
  const clock = useRef({ base: 0, at: 0, playing: false, rate: 1 });
  const audios = useRef<HTMLAudioElement[]>([]);
  const nowOf = () => {
    const c = clock.current;
    return c.playing ? c.base + (performance.now() - c.at) * c.rate : c.base;
  };
  const audioDur = useRef(0);
  const duration = loaded ? Math.max(loaded.rec.end + 3000, audioDur.current) : 0;
  const durRef = useRef(0);
  durRef.current = duration;
  const loopRef = useRef(loop);
  loopRef.current = loop;

  const syncAudio = (force: boolean) => {
    const t = nowOf();
    const c = clock.current;
    audios.current.forEach((a) => {
      a.playbackRate = c.rate;
      if (!c.playing || a.muted) {
        if (!a.paused) a.pause();
        return;
      }
      const inRange = !isNaN(a.duration) ? t / 1000 < a.duration : true;
      if (!inRange) return;
      if (force || Math.abs(a.currentTime * 1000 - t) > 120) a.currentTime = t / 1000;
      if (a.paused) a.play().catch(() => {});
    });
  };

  const seek = useCallback((t: number) => {
    const c = clock.current;
    c.base = Math.max(0, Math.min(t, durRef.current));
    c.at = performance.now();
    setNow(c.base);
    syncAudio(true);
  }, []);

  const setPlay = useCallback((p: boolean) => {
    const c = clock.current;
    c.base = nowOf();
    c.at = performance.now();
    c.playing = p;
    setPlaying(p);
    syncAudio(true);
  }, []);

  function load(l: Loaded) {
    audios.current.forEach((a) => a.pause());
    audioDur.current = 0;
    audios.current = l.tracks.map((t) => {
      const a = new Audio(t.url);
      a.preload = "auto";
      a.muted = !t.on;
      a.addEventListener("loadedmetadata", () => {
        audioDur.current = Math.max(audioDur.current, a.duration * 1000);
        setNow((n) => n + 0); // 触发重算时长
      });
      return a;
    });
    watched.current.add(l.name);
    setErr("");
    setLoaded(l);
    clock.current = { base: 0, at: performance.now(), playing: false, rate: clock.current.rate };
    setPlaying(false);
    setNow(0);
    setLoop((lp) => ({ ...lp, a: 0, b: null }));
  }

  useEffect(() => {
    if (!playing) return;
    let raf = 0;
    let lastSync = 0;
    const tick = () => {
      let t = nowOf();
      const lp = loopRef.current;
      const b = lp.b ?? durRef.current;
      if (lp.on && t >= b) {
        seek(lp.a);
        t = lp.a;
      } else if (!lp.on && t >= durRef.current) {
        setPlay(false);
        return;
      }
      setNow(t);
      if (performance.now() - lastSync > 300) {
        lastSync = performance.now();
        syncAudio(false);
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [playing, seek, setPlay]);

  const changeRate = (r: number) => {
    const c = clock.current;
    c.base = nowOf();
    c.at = performance.now();
    c.rate = r;
    setRate(r);
    syncAudio(true);
  };
  const toggleTrack = (i: number) => {
    if (!loaded) return;
    const tracks = loaded.tracks.map((t, j) => (j === i ? { ...t, on: !t.on } : t));
    audios.current[i].muted = !tracks[i].on;
    setLoaded({ ...loaded, tracks });
    syncAudio(true);
  };

  // 键盘：空格播放/暂停，←/→ 前后 2 秒，[ / ] 调速。
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.target as HTMLElement).closest("textarea, input, select")) return;
      if (e.key === " ") {
        e.preventDefault();
        setPlay(!clock.current.playing);
      } else if (e.key === "ArrowLeft") seek(nowOf() - 2000);
      else if (e.key === "ArrowRight") seek(nowOf() + 2000);
      else if (e.key === "[" || e.key === "]") {
        const i = SPEEDS.indexOf(clock.current.rate) + (e.key === "]" ? 1 : -1);
        if (SPEEDS[i]) changeRate(SPEEDS[i]);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [seek, setPlay]);

  // —— 打分与保存 ——
  const exportData = useCallback(
    (r: Ratings) => ({
      round: ROUND,
      savedAt: new Date().toISOString(),
      recordingsWatched: [...watched.current],
      general: r.general,
      variants: presets.map((p) => ({ id: p.id, name: p.name, scene: p.scene, summary: p.summary, rating: r.variants[p.id]?.rating ?? 0, note: r.variants[p.id]?.note ?? "" })),
    }),
    [presets],
  );
  const exportRef = useRef(exportData);
  exportRef.current = exportData;
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false; // 只在用户改了打分后保存，载入时不写文件
      return;
    }
    try {
      localStorage.setItem(LS_KEY, JSON.stringify(ratings));
    } catch {}
    setSaveMsg("保存中…");
    const t = setTimeout(async () => {
      try {
        const res = await fetch(`api/ratings/${ROUND}`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify(exportRef.current(ratings), null, 2) });
        const j = await res.json();
        setSaveMsg(res.ok ? `已保存到 ${j.path}` : `保存失败：${j.error ?? res.status}（已存浏览器，可点「导出 JSON」）`);
      } catch {
        setSaveMsg("服务不可用，已存浏览器，可点「导出 JSON」");
      }
    }, 600);
    return () => clearTimeout(t);
  }, [ratings]);

  const rate1 = (id: string, patch: Partial<Rating>) =>
    setRatings((r) => ({ ...r, variants: { ...r.variants, [id]: { ...{ rating: 0, note: "" }, ...r.variants[id], ...patch } } }));
  const download = () => {
    const blob = new Blob([JSON.stringify(exportData(ratings), null, 2)], { type: "application/json" });
    const a = document.createElement("a");
    a.href = URL.createObjectURL(blob);
    a.download = `${ROUND}.ratings.json`;
    a.click();
  };

  const shown = focus ? presets.filter((p) => p.id === focus) : presets;
  const markers = useMemo(
    () => (loaded && duration ? loaded.rec.utts.map((u) => ({ k: u.key, x: (u.first / duration) * 100, speak: u.stream === "speak" })) : []),
    [loaded, duration],
  );

  return (
    <div
      className="app"
      onDragOver={(e) => e.preventDefault()}
      onDrop={(e) => {
        e.preventDefault();
        onDrop(e.dataTransfer.files);
      }}
    >
      <header className="bar">
        <div className="row">
          <strong>Vox 字幕观看平台</strong>
          <span className="muted">显示预设 · {presets.length} 个</span>
          <select value={loaded?.name ?? ""} onChange={(e) => openRemote(e.target.value)} title="录制">
            {loaded && !list.includes(loaded.name) && <option value={loaded.name}>{loaded.name}</option>}
            {list.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
          <span className="muted">（也可以把 .jsonl 和音频一起拖进页面）</span>
          {loaded && <span className="muted">{loaded.rec.snapshots} 条快照 · {loaded.rec.utts.length} 句 · {loaded.rec.header.note}</span>}
        </div>
        <div className="row">
          <button className="play" onClick={() => setPlay(!playing)} disabled={!loaded} data-testid="play">
            {playing ? "暂停" : "播放"}
          </button>
          <span className="time" data-testid="time">
            {fmt(now)} / {fmt(duration)}
          </span>
          <div className="seek">
            <input type="range" min={0} max={duration || 1} step={10} value={now} onChange={(e) => seek(+e.target.value)} data-testid="seek" />
            <div className="marks">
              {markers.map((m) => (
                <i key={m.k} style={{ left: `${m.x}%`, background: m.speak ? "#9fd3ff" : "#ffd166" }} />
              ))}
              {loop.on && (
                <b style={{ left: `${(loop.a / (duration || 1)) * 100}%`, right: `${100 - ((loop.b ?? duration) / (duration || 1)) * 100}%` }} />
              )}
            </div>
          </div>
        </div>
        <div className="row">
          <label>
            倍速
            <select value={rate} onChange={(e) => changeRate(+e.target.value)} data-testid="rate">
              {SPEEDS.map((s) => (
                <option key={s} value={s}>
                  {s}×
                </option>
              ))}
            </select>
          </label>
          <label>
            <input type="checkbox" checked={loop.on} onChange={(e) => setLoop({ ...loop, on: e.target.checked })} /> 循环
          </label>
          <button onClick={() => setLoop({ ...loop, on: true, a: now })}>A 点 {fmt(loop.a)}</button>
          <button onClick={() => setLoop({ ...loop, on: true, b: now > loop.a ? now : null })}>B 点 {loop.b === null ? "结尾" : fmt(loop.b)}</button>
          <button onClick={() => setLoop({ ...loop, a: 0, b: null })}>整段</button>
          <span className="sep" />
          {loaded?.tracks.map((t, i) => (
            <label key={t.url}>
              <input type="checkbox" checked={t.on} onChange={() => toggleTrack(i)} /> {t.label}
            </label>
          ))}
          <span className="sep" />
          <label>
            背景
            <select value={bg} onChange={(e) => setBg(e.target.value)}>
              {Object.keys(BACKGROUNDS).map((b) => (
                <option key={b}>{b}</option>
              ))}
            </select>
          </label>
          <label>
            每行
            <select value={cols} onChange={(e) => setCols(+e.target.value)}>
              {[1, 2, 3].map((c) => (
                <option key={c} value={c}>
                  {c} 个
                </option>
              ))}
            </select>
          </label>
          <span className="muted">空格 播放/暂停 · ←/→ 2 秒 · [ ] 调速</span>
        </div>
        {err && <div className="err">{err}</div>}
      </header>

      {loaded && style && (
        <main className="grid" style={{ gridTemplateColumns: `repeat(${focus ? 1 : cols}, minmax(0, 1fr))` } as CSSProperties}>
          {shown.map((p) => (
            <Panel key={p.id} p={p} rec={loaded.rec} base={style} now={now} bg={BACKGROUNDS[bg]} r={ratings.variants[p.id]} onRate={(x) => rate1(p.id, x)} focused={focus === p.id} onFocus={() => setFocus(focus ? null : p.id)} />
          ))}
        </main>
      )}

      <footer className="foot">
        <label className="general">
          总体备注（比较、组合想法……）
          <textarea value={ratings.general} onChange={(e) => setRatings({ ...ratings, general: e.target.value })} rows={3} />
        </label>
        <div className="row">
          <button onClick={download}>导出 JSON</button>
          <span className="muted" data-testid="save">{saveMsg}</span>
        </div>
      </footer>
    </div>
  );
}

function Panel({ p, rec, base, now, bg, r, onRate, focused, onFocus }: { p: Preset; rec: Recording; base: Style; now: number; bg: string; r?: Rating; onRate: (p: Partial<Rating>) => void; focused: boolean; onFocus: () => void }) {
  const style = useMemo(() => withPreset(base, p), [base, p]);
  const ref = useRef<HTMLDivElement>(null);
  const [w, setW] = useState(0);
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setW(el.clientWidth));
    ro.observe(el);
    setW(el.clientWidth);
    return () => ro.disconnect();
  }, []);
  const k = w / CANVAS_W;
  return (
    <section className="panel" data-variant={p.id}>
      <div ref={ref} className="screen" style={{ height: CANVAS_H * k, background: bg }}>
        <div style={{ width: CANVAS_W, height: CANVAS_H, transform: `scale(${k})`, transformOrigin: "0 0", position: "relative" }}>
          <CaptionScreen style={style} rec={rec} now={now} height={CANVAS_H} />
        </div>
      </div>
      <div className="meta">
        <div className="row">
          <strong>{p.name}</strong>
          <span className="stars">
            {[1, 2, 3, 4, 5].map((n) => (
              <button key={n} className={(r?.rating ?? 0) >= n ? "on" : ""} onClick={() => onRate({ rating: r?.rating === n ? 0 : n })} title={`${n} 分`} data-testid={`star-${p.id}-${n}`}>
                ★
              </button>
            ))}
          </span>
          <button className="link" onClick={onFocus}>
            {focused ? "回到并排" : "单独放大"}
          </button>
        </div>
        <p className="summary">
          <b>适合：</b>
          {p.scene}
        </p>
        <p className="summary">{p.summary}</p>
        <textarea placeholder="备注：哪里好/不好、适合什么场景、想怎么微调……" value={r?.note ?? ""} onChange={(e) => onRate({ note: e.target.value })} rows={2} data-testid={`note-${p.id}`} />
      </div>
    </section>
  );
}
