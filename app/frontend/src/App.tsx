import { useCallback, useEffect, useRef, useState } from "react";
import { Events } from "@wailsio/runtime";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { KeyStatus, Options } from "../bindings/github.com/w23x0/Vox/app";
import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Caption, Status } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Device, Program } from "../bindings/github.com/w23x0/Vox/app/audio/models";
import * as AppEvents from "../bindings/events";

// —— 字幕 ——
// 后端推来的是"同一句话的完整快照"，按 ID 覆盖即可；译文用 ref 挂到对应原文那一行，两行并排显示。
type Row = { source?: string; target?: string; done: boolean };
type Board = { order: string[]; rows: Record<string, Row>; alias: Record<string, string> };
const emptyBoard = (): Board => ({ order: [], rows: {}, alias: {} });
const MAX_ROWS = 80;

function applyCaption(b: Board, c: Caption): Board {
  const rowId = c.role === "source" ? c.id : c.ref || b.alias[c.id] || c.id;
  const rows = { ...b.rows };
  let order = b.order;
  const row: Row = { ...(rows[rowId] ?? { done: false }) };
  if (!rows[rowId]) order = [...order, rowId];
  if (c.role === "source") row.source = c.text;
  else {
    row.target = c.text;
    row.done = c.final;
  }
  rows[rowId] = row;
  const alias = c.role === "target" ? { ...b.alias, [c.id]: rowId } : b.alias;
  if (order.length > MAX_ROWS) {
    for (const id of order.slice(0, order.length - MAX_ROWS)) delete rows[id];
    order = order.slice(-MAX_ROWS);
  }
  return { order, rows, alias };
}

// —— 设置记忆（只是便利，读写失败就当没有）——
type Settings = { listenSrc: string; listenDst: string; speakSrc: string; speakDst: string; program: string; mic: string };
const defaults: Settings = { listenSrc: "auto", listenDst: "zh", speakSrc: "auto", speakDst: "en", program: "", mic: "" };
function loadSettings(): Settings {
  try {
    return { ...defaults, ...JSON.parse(localStorage.getItem("vox.settings") || "{}") };
  } catch {
    return defaults;
  }
}
function saveSettings(s: Settings) {
  try {
    localStorage.setItem("vox.settings", JSON.stringify(s));
  } catch {
    /* 忽略 */
  }
}

const stateText: Record<string, string> = {
  connecting: "连接中",
  running: "翻译中",
  reconnecting: "重连中",
  stopped: "已停止",
  error: "出错",
};
const isActive = (s?: Status) => !!s && ["connecting", "running", "reconnecting"].includes(s.state);
const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function App() {
  const [options, setOptions] = useState<Options>({ sources: [], targets: [] });
  const [key, setKey] = useState<KeyStatus>({ set: false, source: "" });
  const [settings, setSettings] = useState<Settings>(loadSettings);
  const [status, setStatus] = useState<Partial<Record<Kind, Status>>>({});
  const [boards, setBoards] = useState<Record<string, Board>>({ listen: emptyBoard(), speak: emptyBoard() });

  useEffect(() => {
    VoxService.Options().then(setOptions);
    VoxService.KeyStatus().then(setKey);
    const offStatus = Events.On(AppEvents.Status, (ev) => setStatus((s) => ({ ...s, [ev.data.kind]: ev.data })));
    const offCaption = Events.On(AppEvents.Caption, (ev) =>
      setBoards((b) => ({ ...b, [ev.data.kind]: applyCaption(b[ev.data.kind], ev.data) })),
    );
    return () => {
      offStatus();
      offCaption();
    };
  }, []);

  const update = (patch: Partial<Settings>) =>
    setSettings((s) => {
      const n = { ...s, ...patch };
      saveSettings(n);
      return n;
    });

  return (
    <div className="app">
      <header>
        <h1>Vox 实时翻译</h1>
        <KeyBar status={key} onSaved={setKey} />
      </header>
      <main>
        <Panel
          kind={Kind.Listen}
          title="听进来"
          hint="抓取某个程序的声音，翻译后播放到耳机"
          options={options}
          src={settings.listenSrc}
          dst={settings.listenDst}
          onLang={(listenSrc, listenDst) => update({ listenSrc, listenDst })}
          device={settings.program}
          onDevice={(program) => update({ program })}
          status={status[Kind.Listen]}
          board={boards.listen}
          onClear={() => setBoards((b) => ({ ...b, listen: emptyBoard() }))}
          keyReady={key.set}
        />
        <Panel
          kind={Kind.Speak}
          title="说出去"
          hint="麦克风翻译后输出到「Vox 虚拟麦克风」，在 Discord 等软件里把它选为输入设备"
          options={options}
          src={settings.speakSrc}
          dst={settings.speakDst}
          onLang={(speakSrc, speakDst) => update({ speakSrc, speakDst })}
          device={settings.mic}
          onDevice={(mic) => update({ mic })}
          status={status[Kind.Speak]}
          board={boards.speak}
          onClear={() => setBoards((b) => ({ ...b, speak: emptyBoard() }))}
          keyReady={key.set}
        />
      </main>
    </div>
  );
}

function KeyBar({ status, onSaved }: { status: KeyStatus; onSaved: (k: KeyStatus) => void }) {
  const [editing, setEditing] = useState(false);
  const [value, setValue] = useState("");
  const [error, setError] = useState("");
  const save = () => {
    setError("");
    VoxService.SaveKey(value)
      .then((k) => {
        onSaved(k);
        setValue("");
        setEditing(false);
      })
      .catch((e) => setError(errMsg(e)));
  };
  const label = !status.set ? "未设置" : status.source === "keyring" ? "已保存在系统钥匙串" : "来自环境变量（开发用）";
  return (
    <div className="keybar">
      <span className={status.set ? "ok" : "warn"}>百炼 API Key：{label}</span>
      {editing || !status.set ? (
        <>
          <input
            type="password"
            placeholder="sk-…"
            value={value}
            autoComplete="off"
            onChange={(e) => setValue(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && value && save()}
          />
          <button onClick={save} disabled={!value}>
            保存
          </button>
          {status.set && <button onClick={() => setEditing(false)}>取消</button>}
        </>
      ) : (
        <button onClick={() => setEditing(true)}>更换</button>
      )}
      {error && <span className="error">{error}</span>}
    </div>
  );
}

type PanelProps = {
  kind: Kind;
  title: string;
  hint: string;
  options: Options;
  src: string;
  dst: string;
  onLang: (src: string, dst: string) => void;
  device: string;
  onDevice: (id: string) => void;
  status?: Status;
  board: Board;
  onClear: () => void;
  keyReady: boolean;
};

function Panel(p: PanelProps) {
  const listen = p.kind === Kind.Listen;
  const [devices, setDevices] = useState<(Program | Device)[]>([]);
  const [error, setError] = useState("");
  const active = isActive(p.status);

  const refresh = useCallback(() => {
    const req = listen ? VoxService.Programs() : VoxService.Microphones();
    req.then((list) => setDevices(list ?? [])).catch((e) => setError(errMsg(e)));
  }, [listen]);
  useEffect(refresh, [refresh]);

  // 状态事件里的错误优先展示（会话中途断开、重连失败等）。
  useEffect(() => {
    if (p.status?.state === "error") setError(p.status.detail || "未知错误");
  }, [p.status]);

  const start = () => {
    setError("");
    VoxService.Start({
      kind: p.kind,
      program: listen ? p.device : "",
      mic: listen ? "" : p.device,
      source: p.src,
      target: p.dst,
    }).catch((e) => setError(errMsg(e)));
  };

  const scroller = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const el = scroller.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [p.board]);

  const label = (d: Program | Device) =>
    "detail" in d ? `${d.name}${d.detail ? " — " + d.detail : ""}` : `${d.name}${d.default ? "（默认）" : ""}`;
  const missing = p.device !== "" && !devices.some((d) => d.id === p.device);

  return (
    <section className="panel">
      <div className="panel-head">
        <h2>{p.title}</h2>
        <span className={`badge ${p.status?.state ?? "idle"}`}>{p.status ? stateText[p.status.state] : "未开始"}</span>
      </div>
      <p className="hint">{p.hint}</p>

      <div className="form">
        <label>
          源语言
          <select value={p.src} disabled={active} onChange={(e) => p.onLang(e.target.value, p.dst)}>
            {(p.options.sources ?? []).map((l) => (
              <option key={l.code} value={l.code}>
                {l.name}
              </option>
            ))}
          </select>
        </label>
        <label>
          目标语言
          <select value={p.dst} disabled={active} onChange={(e) => p.onLang(p.src, e.target.value)}>
            {(p.options.targets ?? []).map((l) => (
              <option key={l.code} value={l.code}>
                {l.name}
              </option>
            ))}
          </select>
        </label>
        <label className="wide">
          {listen ? "要抓的程序" : "麦克风"}
          <div className="row">
            <select value={p.device} disabled={active} onChange={(e) => p.onDevice(e.target.value)} onFocus={refresh}>
              <option value="">{listen ? "请选择正在出声的程序" : "系统默认麦克风"}</option>
              {missing && <option value={p.device}>{p.device}（当前没有声音）</option>}
              {devices.map((d) => (
                <option key={d.id} value={d.id}>
                  {label(d)}
                </option>
              ))}
            </select>
            <button onClick={refresh} disabled={active} title="刷新列表">
              刷新
            </button>
          </div>
        </label>
      </div>

      <div className="actions">
        {active ? (
          <button className="stop" onClick={() => VoxService.Stop(p.kind)}>
            停止
          </button>
        ) : (
          <button className="start" onClick={start} disabled={!p.keyReady || (listen && !p.device)}>
            开始
          </button>
        )}
        <button onClick={p.onClear} disabled={p.board.order.length === 0}>
          清空字幕
        </button>
        {p.src !== "auto" && <span className="note">指定源语言会改用旧版 qwen3.5 模型（需要该模型有额度）</span>}
        {p.status?.state === "reconnecting" && p.status.detail && <span className="note">{p.status.detail}</span>}
      </div>
      {error && <div className="error">{error}</div>}

      <div className="captions" ref={scroller}>
        {p.board.order.length === 0 && <div className="empty">字幕会显示在这里</div>}
        {p.board.order.map((id) => {
          const r = p.board.rows[id];
          return (
            <div key={id} className={`line ${r.done ? "" : "live"}`}>
              {r.source && <div className="src">{r.source}</div>}
              {r.target && <div className="dst">{r.target}</div>}
            </div>
          );
        })}
      </div>
    </section>
  );
}
