import { useCallback, useEffect, useRef, useState } from "react";
import type { Style } from "./style";

// 字幕条目（cue）的增删，与承载方和传输方式无关：调用方把收到的字幕快照交给 push，拿 cues 去画。
// 规则只有两条：最多保留最近 style.maxCues 条，旧的先淡出；结束的条目停留 style.hideAfter 秒后淡出。
// 分句由上游负责，这里不做任何按长度/行数的特殊处理。

// CaptionInput 是一条字幕快照：同一条字幕会多次到达，每次带着到目前为止的完整文本。
export type CaptionInput = {
  stream: string; // 来源（比如哪条流水线），不同来源的条目互不合并
  role: "source" | "target" | string; // 原文 / 译文
  id: string; // 同一条字幕的所有快照共享 ID
  ref?: string; // 译文所对应原文的 ID，用来把原文和译文放进同一个条目
  text: string;
  final: boolean;
};

export type Cue = {
  key: string;
  stream: string;
  source?: string;
  target?: string;
  stable: number; // 译文里上一个快照就已存在的前缀长度，「平滑」更新时只让后面新增的部分淡入
  final: boolean;
  at: number; // 最近一次更新的时间
  leaving: boolean; // 正在淡出，淡出结束后删除
};

const commonPrefix = (a: string, b: string) => {
  let i = 0;
  while (i < a.length && i < b.length && a[i] === b[i]) i++;
  return i;
};

// 把超过 maxCues 的最旧条目标成淡出。
function trim(cues: Cue[], maxCues: number): Cue[] {
  const active = cues.filter((c) => !c.leaving);
  const over = new Set(active.slice(0, Math.max(0, active.length - maxCues)).map((c) => c.key));
  return over.size ? cues.map((c) => (over.has(c.key) ? { ...c, leaving: true } : c)) : cues;
}

export function useCues(style: Style | null) {
  const [cues, setCues] = useState<Cue[]>([]);
  const styleRef = useRef(style);
  styleRef.current = style;
  const alias = useRef<Record<string, string>>({}); // 译文后续快照可能不再带 ref，记下 译文ID → 原文ID

  const push = useCallback((c: CaptionInput) => {
    const st = styleRef.current;
    if (!st) return;
    const aliasKey = `${c.stream}:${c.id}`;
    const rowId = c.role === "source" ? c.id : c.ref || alias.current[aliasKey] || c.id;
    if (c.role !== "source") alias.current[aliasKey] = rowId;
    const key = `${c.stream}:${rowId}`;
    setCues((prev) => {
      const i = prev.findIndex((x) => x.key === key);
      const base: Cue = i >= 0 ? prev[i] : { key, stream: c.stream, stable: 0, final: false, at: 0, leaving: false };
      const next: Cue = { ...base, at: Date.now() };
      if (c.role === "source") next.source = c.text;
      else {
        next.stable = commonPrefix(base.target ?? "", c.text);
        next.target = c.text;
        next.final = c.final;
      }
      return trim(i >= 0 ? prev.map((x, j) => (j === i ? next : x)) : [...prev, next], st.maxCues);
    });
  }, []);

  // 撤掉某个来源的所有条目（比如关掉「包含说出去」）。
  const drop = useCallback((stream: string) => setCues((cs) => cs.filter((c) => c.stream !== stream)), []);

  // 保留条数变小时立刻收缩。
  const maxCues = style?.maxCues ?? 0;
  useEffect(() => setCues((cs) => trim(cs, maxCues)), [maxCues]);

  // 结束的条目停留 hideAfter 秒后淡出。
  useEffect(() => {
    const t = setInterval(() => {
      const st = styleRef.current;
      if (!st || st.hideAfter <= 0) return;
      const now = Date.now();
      setCues((cs) => {
        const stale = cs.filter((c) => !c.leaving && c.final && now - c.at > st.hideAfter * 1000);
        return stale.length ? cs.map((c) => (stale.includes(c) ? { ...c, leaving: true } : c)) : cs;
      });
    }, 500);
    return () => clearInterval(t);
  }, []);

  // 淡出动画放完再删。
  const removing = useRef(new Set<string>());
  useEffect(() => {
    for (const c of cues) {
      if (!c.leaving || removing.current.has(c.key)) continue;
      removing.current.add(c.key);
      setTimeout(() => {
        removing.current.delete(c.key);
        setCues((cs) => cs.filter((x) => x.key !== c.key || !x.leaving));
      }, styleRef.current?.fadeOut ?? 0);
    }
  }, [cues]);

  return { cues, push, drop };
}
