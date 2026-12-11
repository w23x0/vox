import type { Pace } from "../../bindings/github.com/w23x0/Vox/app/captionstyle/models";

// 字幕快照（app/captionfeed 格式）→ 显示用的时间线。录制回放和实时字幕共用。
//
// 显示是「给定时刻 → 画面」的纯函数：拖进度、变速、循环都只是换一个时刻重新算；实时显示时 now 就是现在。
// 计算只用到 t ≤ now 的快照，所以同一份数据实时喂进来和事后回放，画面完全一样。
// 这里把每一侧文字的每次修订、每个字第一次出现的时刻都预先算好。

// speaker：说话人名字（可选，插件推来的多人字幕带它），显示时做句首标签。
export type Snapshot = { t: number; stream: string; id: string; role: string; ref?: string; text: string; final: boolean; speaker?: string };
export type AudioTrack = { file: string; stream?: string; kind: string };
export type Header = {
  vox: string;
  v: number;
  start: string;
  streams?: { id: string; from?: string; to?: string }[];
  audio?: AudioTrack[];
  note?: string;
};

// 一侧文字（原文或译文）的一次修订。
export type Rev = {
  t: number;
  text: string;
  final: boolean;
  stable: number; // 与上一次修订相同的前缀长度；小于上一次长度说明发生了改写
  arrive: number[]; // 每个字第一次以当前内容出现的时刻
  prev?: string; // 发生改写时，上一次的文字
};
export type Side = { revs: Rev[]; finalT: number }; // finalT = Infinity 表示录制结束前没定稿
export type Utt = { key: string; stream: string; speaker?: string; src: Side; tgt: Side; first: number };
export type Recording = { header: Header; utts: Utt[]; streams: string[]; end: number; snapshots: number };

const commonPrefix = (a: string, b: string) => {
  let i = 0;
  while (i < a.length && i < b.length && a[i] === b[i]) i++;
  return i;
};

// Timeline 把一条条字幕快照累积成回放用的时间线。录制文件一次性喂完；实时字幕来一条喂一条，
// 每次 push 后 recording() 给出一个新对象（引用变了，React 据此重算），内部的句子对象是共享的。
export class Timeline {
  header: Header;
  private byKey = new Map<string, Utt>();
  private alias = new Map<string, string>(); // 译文后续快照可能不带 ref：记下 译文ID → 原文ID
  private order: Utt[] = [];
  private end = 0;
  private n = 0;

  // keep：只保留最近这么多句（实时显示时防止无限增长；0 = 不限）。
  constructor(header?: Header, private keep = 0) {
    this.header = header ?? { vox: "captions", v: 1, start: "" };
  }

  push(s: Snapshot) {
    this.n++;
    this.end = Math.max(this.end, s.t);
    const ak = `${s.stream}:${s.id}`;
    const row = s.role === "source" ? s.id : s.ref || this.alias.get(ak) || s.id;
    if (s.role !== "source") this.alias.set(ak, row);
    const key = `${s.stream}:${row}`;
    let u = this.byKey.get(key);
    if (!u) {
      u = { key, stream: s.stream, src: { revs: [], finalT: Infinity }, tgt: { revs: [], finalT: Infinity }, first: s.t };
      this.byKey.set(key, u);
      this.order.push(u);
      if (this.keep && this.order.length > this.keep) {
        const old = this.order.shift()!;
        this.byKey.delete(old.key);
        for (const [k, v] of this.alias) if (`${old.stream}:${v}` === old.key) this.alias.delete(k);
      }
    }
    if (s.speaker) u.speaker = s.speaker;
    const side = s.role === "source" ? u.src : u.tgt;
    const prev = side.revs[side.revs.length - 1];
    if (prev?.final) return;
    if (prev && prev.text === s.text && !s.final) return;
    const prevText = prev?.text ?? "";
    const stable = commonPrefix(prevText, s.text);
    const arrive = prev ? prev.arrive.slice(0, stable) : [];
    for (let j = stable; j < s.text.length; j++) arrive.push(s.t);
    side.revs.push({ t: s.t, text: s.text, final: s.final, stable, arrive, prev: stable < prevText.length ? prevText : undefined });
    if (s.final) side.finalT = s.t;
  }

  // 撤掉某一路的全部句子（比如关掉「也显示我说的」）。
  drop(stream: string) {
    this.order = this.order.filter((u) => u.stream !== stream);
    for (const [k, u] of this.byKey) if (u.stream === stream) this.byKey.delete(k);
  }

  recording(): Recording {
    // 模型会出空句（原文译文都是空的），显示层一律忽略。
    const utts = this.order.filter((u) => [...u.src.revs, ...u.tgt.revs].some((r) => r.text.trim()));
    const streams = [...new Set(utts.map((u) => u.stream))];
    return { header: this.header, utts, streams, end: this.end, snapshots: this.n };
  }
}

export function parseRecording(text: string): Recording {
  const lines = text.split("\n").filter((l) => l.trim());
  if (!lines.length) throw new Error("空文件");
  const first = JSON.parse(lines[0]);
  const tl = new Timeline(first.vox === "captions" ? first : undefined);
  for (let i = first.vox === "captions" ? 1 : 0; i < lines.length; i++) tl.push(JSON.parse(lines[i]) as Snapshot);
  return tl.recording();
}

// —— 吐字节奏：把「字到达的时刻」变成「字放出来显示的时刻」——

// 吐字节奏的取值见 captionstyle.Pace：raw 到了就显示；smooth 匀速放出（cps 每秒汉字当量），落后超过 maxLag 毫秒就追上；
// delay 固定延迟 delay 毫秒后匀速放出；chunk 攒到标点（或定稿）再整段放出；sentence 整句定稿才放出。

const cjk = /[⺀-鿿가-힯＀-￯　-〿]/;
// 一个字占多少「汉字当量」：拉丁字母大约 0.4 个，空格更短。
const weight = (c: string) => (cjk.test(c) ? 1 : c === " " ? 0.25 : 0.4);
const boundary = /[，。！？；：、,.!?;:…—]/;

// 每次修订一份「每个字的放出时刻」数组（Infinity = 还没放出）。数组都是不减的，所以可见的字总是一个前缀。
export function releaseTimes(side: Side, pace: Pace): number[][] {
  const out: number[][] = [];
  let prev: number[] = [];
  for (const r of side.revs) {
    const rel = prev.slice(0, r.stable);
    const len = r.text.length;
    switch (pace.mode) {
      case "smooth":
      case "delay": {
        let last = rel.length ? rel[rel.length - 1] : -Infinity;
        const lag = pace.mode === "delay" ? pace.delay : 0;
        for (let j = r.stable; j < len; j++) {
          let x = Math.max(r.arrive[j] + lag, last + (weight(r.text[j]) / (pace.cps || 12)) * 1000);
          if (pace.mode === "smooth") x = Math.min(x, r.arrive[j] + (pace.maxLag || 1500));
          rel.push(x);
          last = x;
        }
        break;
      }
      case "chunk":
      case "sentence": {
        let b = 0; // 可以放出的前缀长度
        if (r.final) b = len;
        else if (pace.mode === "chunk") for (let j = len - 1; j >= 0; j--) if (boundary.test(r.text[j])) { b = j + 1; break; }
        for (let j = r.stable; j < len; j++) rel.push(Infinity);
        for (let j = 0; j < b; j++) if (rel[j] === Infinity) rel[j] = r.t;
        break;
      }
      default: // raw
        for (let j = r.stable; j < len; j++) rel.push(r.arrive[j]);
    }
    out.push(rel);
    prev = rel;
  }
  return out;
}

// 某一侧在 now 时刻的样子：用哪次修订、放出了几个字。
export type SideView = { rev: Rev; rel: number[]; n: number; k: number };

export function sideAt(side: Side, rels: number[][], now: number): SideView | null {
  const revs = side.revs;
  let lo = 0,
    hi = revs.length - 1,
    k = -1;
  while (lo <= hi) {
    const m = (lo + hi) >> 1;
    if (revs[m].t <= now) {
      k = m;
      lo = m + 1;
    } else hi = m - 1;
  }
  if (k < 0) return null;
  const rel = rels[k];
  let n = 0;
  while (n < rel.length && rel[n] <= now) n++;
  return { rev: revs[k], rel, n, k };
}

// 最早什么时候能看到第一个字（Infinity = 永远看不到）。
export function visibleFrom(side: Side, rels: number[][]): number {
  const revs = side.revs;
  for (let k = 0; k < revs.length; k++) {
    if (!revs[k].text.trim()) continue;
    const c = Math.max(revs[k].t, rels[k][0]);
    if (k + 1 >= revs.length || c < revs[k + 1].t) return c;
  }
  return Infinity;
}

// 定稿且全部放出的时刻（Infinity = 没定稿）。
export function doneAt(side: Side, rels: number[][]): number {
  if (side.finalT === Infinity || !side.revs.length) return Infinity;
  const k = side.revs.length - 1;
  const rel = rels[k];
  return Math.max(side.revs[k].t, rel.length ? rel[rel.length - 1] : 0);
}
