import { createContext, useCallback, useContext, useMemo, useRef, useState, type ReactNode } from "react";
import { toastManager } from "@/components/ui/toast";
import { errorMessage, useAppState } from "@/framework/app-state";
import {
  isSending,
  needKey,
  needsBeforeLaunch,
  needsForRoute,
  sourceValue,
  streamChoices,
  type Need,
  type Source,
  type Want,
} from "@/framework/sources";
import type { PluginState, RequestInfo } from "@/types";

// 用一个插件只有开始和停止。开始背后是：补上缺的、启动、等它说要什么、接来源。
// 哪一步缺东西就停下来等用户补，补完再按开始，从头走一遍，已经做好的步骤不会重做。

/** 关掉窗口也记得的：每个插件上次要什么、接了什么、什么时候用的。 */
type Memory = {
  wants: Record<string, Want[]>;
  sources: Record<string, Record<string, Source>>;
  used: Record<string, number>;
};

type Draft = {
  busy: boolean;
  /** 从没在用的样子开始的。中途来的需求不是。 */
  fresh: boolean;
  ports: string[];
  /** 等用户选来源的那一份。 */
  ask: string;
  needs: Need[];
  values: Record<string, string>;
  /** 按了开始，还有没填的。 */
  incomplete: boolean;
  error: string;
};

const BLANK: Draft = { busy: false, fresh: true, ports: [], ask: "", needs: [], values: {}, incomplete: false, error: "" };

export type PluginUse = {
  /** 在用时右边是插件的内容，没在用时是开始。 */
  live: boolean;
  starting: boolean;
  /** 要用户点开始的几份。 */
  rows: (Want & Partial<RequestInfo>)[];
  /** 已经接好，或用户说了先不接的。 */
  settled: RequestInfo[];
  draft: Draft;
};

type UseValue = {
  used: Record<string, number>;
  look(plugin: PluginState): PluginUse;
  sourceOf(id: string, want: Want): Source | null;
  pick(id: string, want: Want, source: Source): void;
  /** 使用中换来源，立即生效。 */
  change(id: string, request: RequestInfo, source: Source): void;
  fill(id: string, need: Need, value: string): void;
  start(id: string): Promise<void>;
  stop(id: string): Promise<void>;
};

const STORE = "vox.use";

function load(): Memory {
  const empty: Memory = { wants: {}, sources: {}, used: {} };
  try {
    return { ...empty, ...(JSON.parse(localStorage.getItem(STORE) ?? "{}") as Partial<Memory>) };
  } catch {
    return empty;
  }
}

// 端口照清单原样用的，每次开始都会有，去向也固定，可以记住。另起编号的是对方来了才有的一份，每次都要用户点。
export const isFixed = (plugin: PluginState, want: Want) => Boolean(plugin.manifest.outputs?.some((p) => p.id === want.port.id));
const sourceKey = (plugin: PluginState, want: Want) => (isFixed(plugin, want) ? want.port.id : `each:${want.port.kind}`);

// 这次运行里的选择。临时编号会重新从头排，换了人还是同一个编号，所以连同对方是谁一起认。
const pickKey = (plugin: PluginState, want: Want) =>
  `${plugin.manifest.id}/${want.port.id}${isFixed(plugin, want) ? "" : `/${want.target}`}`;

const UseContext = createContext<UseValue | null>(null);

export function UseProvider({ children }: { children: ReactNode }) {
  const { workspace, state, current, until, call, callWorkspace, refreshState } = useAppState();
  const [memory, setMemory] = useState(load);
  const [drafts, setDrafts] = useState<Record<string, Draft>>({});
  const [picks, setPicks] = useState<Record<string, Source>>({});
  const live = useRef({ memory, drafts, picks });
  const runs = useRef<Record<string, number>>({});

  // 流程要跨很多次等待，读写都走 ref，再同步给界面。
  const store = useMemo(() => {
    const set = <K extends "memory" | "drafts" | "picks">(key: K, value: (typeof live.current)[K]) => {
      live.current = { ...live.current, [key]: value };
      if (key === "memory") {
        setMemory(value as Memory);
        localStorage.setItem(STORE, JSON.stringify(value));
      } else if (key === "drafts") setDrafts(value as Record<string, Draft>);
      else setPicks(value as Record<string, Source>);
    };
    return {
      draft(id: string, patch: Partial<Draft> | null) {
        const { [id]: old = BLANK, ...others } = live.current.drafts;
        set("drafts", patch ? { ...others, [id]: { ...old, ...patch } } : others);
      },
      pick(key: string, source: Source) {
        set("picks", { ...live.current.picks, [key]: source });
      },
      // 停止以后，下次谁来都重新问。固定的去向另外记着，照样填好。
      forget(id: string) {
        set("picks", Object.fromEntries(Object.entries(live.current.picks).filter(([key]) => !key.startsWith(`${id}/`))));
      },
      remember(id: string, patch: { wants?: Want[]; sources?: Record<string, Source>; used?: number }) {
        const m = live.current.memory;
        set("memory", {
          wants: patch.wants ? { ...m.wants, [id]: patch.wants } : m.wants,
          sources: patch.sources ? { ...m.sources, [id]: { ...m.sources[id], ...patch.sources } } : m.sources,
          used: patch.used ? { ...m.used, [id]: patch.used } : m.used,
        });
      },
    };
  }, []);

  const find = useCallback((id: string) => current().workspace?.plugins.find((p) => p.manifest.id === id) ?? null, [current]);

  const sourceIn = useCallback((from: typeof live.current, plugin: PluginState, want: Want): Source | null => {
    const id = plugin.manifest.id;
    return from.picks[pickKey(plugin, want)] ?? from.memory.sources[id]?.[sourceKey(plugin, want)] ?? null;
  }, []);

  const lookIn = useCallback(
    (from: typeof live.current, plugin: PluginState): PluginUse => {
      const id = plugin.manifest.id;
      const wants = from.memory.wants[id] ?? [];
      const requests = plugin.ready ? plugin.requests : [];
      const kept = from.drafts[id];
      // 对方已经走了，填了一半的也作废。
      const draft = kept && (kept.fresh || requests.some((r) => kept.ports.includes(r.port.id))) ? kept : undefined;
      const settled = requests.filter((r) => r.source || r.pending || sourceIn(from, plugin, r)?.type === "none");
      const open = requests.filter((r) => !settled.includes(r));
      const base = { draft: draft ?? BLANK, settled, starting: Boolean(draft?.busy) };
      const rest = { ...base, live: false, rows: requests.length ? requests : wants };
      if (draft?.fresh || !plugin.enabled || !plugin.running) return rest;
      if (!plugin.ready) return { ...rest, starting: true };
      // 没有页面的插件一份都没接上，等于没在用，例如后台重启以后。
      if (!plugin.manifest.views?.length && open.length && open.length === requests.length) return rest;
      return { ...base, live: true, rows: requests.filter((r) => open.includes(r) || draft?.ports.includes(r.port.id)) };
    },
    [sourceIn],
  );

  const begin = useCallback(
    async (id: string, quiet?: RequestInfo) => {
      const plugin = find(id);
      if (!plugin) return;
      const look = lookIn(live.current, plugin);
      const fresh = !look.live;
      const shown: Want[] = quiet ? [quiet] : look.rows;
      const asked = quiet ? [] : look.draft.needs;
      const values = look.draft.values;
      if (asked.some((n) => !values[needKey(n)]?.trim())) {
        store.draft(id, { incomplete: true });
        return;
      }

      const run = (runs.current[id] ?? 0) + 1;
      runs.current[id] = run;
      const canceled = () => runs.current[id] !== run;
      const ports = shown.map((w) => w.port.id);
      if (!quiet) store.draft(id, { busy: true, fresh, ports, ask: "", incomplete: false, error: "" });
      // 停下来等用户补。填过的留着，密钥填错了还能改。
      const wait = (patch: Partial<Draft>, more: Need[] = []) => {
        if (canceled()) return;
        const needs = [...asked, ...more.filter((n) => !asked.some((a) => needKey(a) === needKey(n)))];
        const filled = { ...values };
        for (const n of more) if (n.type === "language") filled[needKey(n)] ??= systemLanguage(current().state?.languages ?? []);
        store.draft(id, { busy: false, fresh, ports, needs, values: filled, incomplete: false, ...patch });
      };

      try {
        await save(id, asked, values);
        if (canceled()) return;

        const early = needsBeforeLaunch(find(id) ?? plugin, current().state);
        if (early.length) return wait({}, early);

        // 暂停留在上次，而现在没有别的内容在发：点开始就是要发。
        const now = current().workspace;
        if (now?.paused && !isSending(now)) await callWorkspace("pauseSending", { paused: false });

        if (!find(id)?.running) await callWorkspace("enablePlugin", { id, enabled: true });
        const stopped = (p: PluginState) => !p.running;
        const reach = (done: (p: PluginState) => boolean, ms: number) =>
          until((w) => {
            const p = w.plugins.find((p) => p.manifest.id === id);
            return p && (stopped(p) || done(p)) ? p : null;
          }, ms);
        const ready = await reach((p) => p.ready, 12_000);
        if (canceled()) return;
        if (!ready || stopped(ready)) return await failed();

        // 插件就绪后才说要什么。知道它上次要什么就等到齐，不知道就稍等一下。
        const known = live.current.memory.wants[id] ?? [];
        if (fresh && ready.manifest.outputs?.length) {
          const has = (p: PluginState, port: string) => p.requests.some((r) => r.port.id === port);
          await reach(
            (p) => (known.length ? known.every((w) => has(p, w.port.id)) : p.requests.some((r) => isFixed(p, r))),
            known.length || !ready.manifest.views?.length ? 3000 : 500,
          );
          if (!known.length) await new Promise((r) => setTimeout(r, 80));
        }
        const up = find(id);
        if (canceled()) return;
        if (!up || stopped(up)) return await failed();

        const targets = up.requests.filter((r) => ports.includes(r.port.id) || (fresh && isFixed(up, r)));
        const chosen: { request: RequestInfo; source: Source; value: string }[] = [];
        let ask: Partial<Draft> | null = null;
        for (const request of targets) {
          const source = sourceIn(live.current, up, request);
          const streams = current().workspace?.streams ?? [];
          const value = source && sourceValue(source, streams);
          // 改过选项以后，原来能接的可能不合要求了。
          const fits = source?.type !== "stream" || request.source === value || streamChoices(request, id, streams).some((c) => c.value === value);
          if (!source || value === null || !fits) {
            ask ??= { ask: request.port.id };
            continue;
          }
          // 发给别人的，去向必须是用户按下开始时看到的那个。
          const seen = shown.find((w) => w.port.id === request.port.id);
          if (request.port.scope !== "local" && source.type !== "none" && seen?.target !== request.target) ask ??= {};
          chosen.push({ request, source, value });
        }
        if (fresh) store.remember(id, { wants: targets.filter((r) => isFixed(up, r)).map(wantOf) });
        const sources: Record<string, Source> = {};
        for (const { request, source } of chosen) {
          if (isFixed(up, request) || source.type !== "none") sources[sourceKey(up, request)] = source;
        }
        store.remember(id, { sources });
        // 中途几个人一起来时，先给选好的，剩下的留着。
        if (ask && (fresh || !chosen.length || !ask.ask)) return wait({ ports: targets.map((r) => r.port.id), ...ask });

        const w = current().workspace;
        const missing = w ? chosen.flatMap((c) => needsForRoute(up, c.request, c.source, w, current().state)) : [];
        const unfilled = missing.filter((n, i) => missing.findIndex((m) => needKey(m) === needKey(n)) === i);
        if (unfilled.length) return wait({}, unfilled);

        for (const { request, value } of chosen) {
          // 前面几步可能让需求换了版本，用最新的。
          const r = find(id)?.requests.find((r) => r.port.id === request.port.id);
          if (canceled()) return;
          if (!r || r.target !== request.target || (r.source ?? "") === value) continue;
          await callWorkspace("setRoute", { id, port: r.port.id, revision: r.revision, source: value });
        }
        if (canceled()) return;
        store.remember(id, { used: Date.now() });
        store.draft(id, null);
      } catch (err) {
        if (canceled()) return;
        if (quiet) toastManager.add({ type: "error", title: errorMessage(err) });
        else await failed(errorMessage(err));
      }

      // 没开始成就退回没在用的样子，不留下开了一半的插件。原因留在开始按钮旁边。
      async function failed(error = "") {
        if (fresh) await callWorkspace("enablePlugin", { id, enabled: false }).catch(() => null);
        wait({ error });
      }

      async function save(id: string, needs: Need[], values: Record<string, string>) {
        const settings: Record<string, string> = {};
        for (const n of needs) {
          const value = values[needKey(n)].trim();
          if (n.type === "key") await call("setKey", { id: n.channel, key: value });
          else if (n.type === "language") await callWorkspace("setPersonalLanguage", { language: value });
          else settings[n.id] = value;
        }
        if (needs.some((n) => n.type === "key")) await refreshState();
        const old = find(id)?.settings ?? {};
        if (Object.entries(settings).some(([k, v]) => old[k] !== v)) {
          await callWorkspace("configurePlugin", { id, settings: { ...old, ...settings } });
        }
      }
    },
    [call, callWorkspace, current, find, lookIn, refreshState, sourceIn, store, until],
  );

  const value = useMemo<UseValue>(() => {
    const now = { memory, drafts, picks };
    return {
      used: memory.used,
      look: (plugin) => lookIn(now, plugin),
      sourceOf(id, want) {
        const plugin = workspace?.plugins.find((p) => p.manifest.id === id);
        return plugin ? sourceIn(now, plugin, want) : null;
      },
      pick(id, want, source) {
        const asked = live.current.drafts[id]?.ask === want.port.id;
        const plugin = find(id);
        if (plugin) store.pick(pickKey(plugin, want), source);
        const request = plugin?.requests.find((r) => r.port.id === want.port.id);
        // 几个人要同一种内容，多半给同一份，其余的跟着填上。
        if (plugin && request && source.type !== "none" && !isFixed(plugin, want)) {
          store.remember(id, { sources: { [sourceKey(plugin, want)]: source } });
        }
        if (plugin && request && source.type === "none" && !isFixed(plugin, want)) {
          // 不给这一位。告诉插件，对方不用等到超时。
          void callWorkspace("setRoute", { id, port: request.port.id, revision: request.revision, source: "" }).catch(() => null);
        }
        // 已经按过开始，就差这一样。
        if (asked) void begin(id);
        // 换了来源，缺的也可能不一样了，下次开始时重新算。
        else if (live.current.drafts[id]) store.draft(id, { needs: [], error: "" });
      },
      change(id, request, source) {
        const plugin = find(id);
        if (plugin) store.pick(pickKey(plugin, request), source);
        void begin(id, request);
      },
      fill(id, need, text) {
        store.draft(id, { values: { ...live.current.drafts[id]?.values, [needKey(need)]: text } });
      },
      start: (id) => begin(id),
      async stop(id) {
        runs.current[id] = (runs.current[id] ?? 0) + 1;
        store.draft(id, null);
        store.forget(id);
        try {
          await callWorkspace("enablePlugin", { id, enabled: false });
        } catch (err) {
          toastManager.add({ type: "error", title: errorMessage(err) });
        }
      },
    };
  }, [begin, callWorkspace, drafts, find, lookIn, memory, picks, sourceIn, store, workspace, state]);

  return <UseContext.Provider value={value}>{children}</UseContext.Provider>;
}

// 语种会跟着选项变，不记，等插件运行起来再看。
const wantOf = ({ port, target, usePersonalLanguage, translate }: RequestInfo): Want => ({ port, target, usePersonalLanguage, translate });

function systemLanguage(known: { code: string }[]): string {
  const code = navigator.language.toLowerCase().split("-")[0];
  return known.some((l) => l.code === code) ? code : "";
}

export function usePluginUse(): UseValue {
  const value = useContext(UseContext);
  if (!value) throw new Error("usePluginUse 必须在 UseProvider 内使用");
  return value;
}
