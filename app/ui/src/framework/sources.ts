import type { PluginState, ProgramInfo, RequestInfo, State, StreamInfo, Workspace } from "@/types";

// 用户选的来源。后台给每一路内容的编号每次都变，所以记的是“哪个插件的哪一份、谁说的”，用时再去找。
export type Source =
  | { type: "microphone" }
  | { type: "program"; id: string; name: string }
  | { type: "stream"; provider: string; name: string; from: string; kind: string; language: string }
  | { type: "none" };

/** 插件要的一份内容。插件没在运行时，用上次记下的。 */
export type Want = Pick<RequestInfo, "port" | "target" | "language" | "usePersonalLanguage" | "translate">;

export type Choice = { value: string; label: string; detail?: string; source: Source };

// 只有收到的内容才分是谁说的。
const fromOf = (s: StreamInfo) => (s.received && (s.speaker || s.source)) || "";

export function streamSource(s: StreamInfo): Source {
  return {
    type: "stream",
    provider: s.provider ?? "",
    name: s.name,
    from: fromOf(s),
    kind: s.kind,
    language: s.language ?? "",
  };
}

/** 换成后台认得的写法。空串是不接，null 是这个来源现在不在。 */
export function sourceValue(source: Source, streams: StreamInfo[]): string | null {
  switch (source.type) {
    case "none":
      return "";
    case "microphone":
      return "microphone";
    case "program":
      return `program:${source.id}`;
    case "stream": {
      const { provider, name, from, kind, language } = source;
      const same = streams.filter((s) => (s.provider ?? "") === provider && s.name === name && s.kind === kind && fromOf(s) === from);
      const found = same.length > 1 ? same.filter((s) => (s.language ?? "") === language) : same;
      // 有两份分不清的就不替用户猜。
      return found.length === 1 ? `stream:${found[0].id}` : null;
    }
  }
}

export function sourceLabel(source: Source): string {
  switch (source.type) {
    case "none":
      return "先不接";
    case "microphone":
      return "麦克风";
    case "program":
      return source.name;
    case "stream": {
      // 收到的内容要紧的是谁说的，别的内容要紧的是哪个插件给的。
      const [owner, ...rest] = source.name.split(" · ");
      return source.from && rest.length ? `${source.from} · ${rest.join(" · ")}` : [owner, ...rest].join(" · ");
    }
  }
}

/** 能接给这份需求的其他内容。插件自己产生的、正翻给它的，都不接回给自己。 */
export function streamChoices(want: Want & Partial<RequestInfo>, owner: string, streams: StreamInfo[]): Choice[] {
  return streams
    .filter((s) => {
      if (s.microphone || s.provider === owner) return false;
      if (s.id === want.stream && want.source !== `stream:${s.id}`) return false;
      if (direct(want, s)) return true;
      return s.kind === "voice" && Boolean(want.translate) && translates(want);
    })
    .map((s) => {
      const source = streamSource(s);
      return { value: `stream:${s.id}`, label: sourceLabel(source), source };
    });
}

const translates = (want: Want) => want.port.kind === "captions" || want.port.kind === "voice";
const direct = (want: Want, s: StreamInfo) => s.kind === want.port.kind && (!want.language || want.language === s.language);

export const takesMicrophone = (want: Want) =>
  want.port.kind === "voice" ? !want.language || Boolean(want.translate) : want.port.kind === "captions" && Boolean(want.translate);
export const takesPrograms = (want: Want) => want.port.kind === "captions" && Boolean(want.translate);

export function programChoice(p: ProgramInfo): Choice {
  return { value: `program:${p.id}`, label: p.name, detail: p.detail, source: { type: "program", id: p.id, name: p.name } };
}

// 开始前还缺的东西。
export type Need =
  | { type: "setting"; id: string; label: string; hint?: string; kind?: string }
  | { type: "language" }
  | { type: "key"; channel: string; name: string };

export const needKey = (n: Need) => (n.type === "setting" ? `setting:${n.id}` : n.type === "key" ? `key:${n.channel}` : "language");

function modelNeed(model: string | undefined, state: State | null): Need[] {
  if (!model || !state) return [];
  const having = state.channels.list.filter((c) => c.models.some((m) => m.id === model));
  if (having.some((c) => c.models.some((m) => m.id === model && !m.unavailable))) return [];
  const locked = having.find((c) => !c.key);
  return locked ? [{ type: "key", channel: locked.id, name: locked.name }] : [];
}

/** 不用等插件运行就看得出缺的：必填的选项，和插件自己要用的模型的密钥。 */
export function needsBeforeLaunch(plugin: PluginState, state: State | null): Need[] {
  const needs: Need[] = (plugin.manifest.settings ?? [])
    .filter((s) => s.required && !plugin.settings[s.id]?.trim())
    .map((s) => ({ type: "setting", id: s.id, label: s.label, hint: s.hint, kind: s.kind }));
  // 要别人内容的插件，用不用得上模型看接了什么，等选好来源再说。
  if (!plugin.manifest.outputs?.length) {
    for (const s of plugin.manifest.settings ?? []) if (s.kind === "model") needs.push(...modelNeed(plugin.settings[s.id], state));
  }
  return needs;
}

/** 接上这个来源还缺什么。能原样交付的什么都不缺。 */
export function needsForRoute(plugin: PluginState, want: Want, source: Source, workspace: Workspace, state: State | null): Need[] {
  if (source.type === "none") return [];
  if (source.type === "microphone" && want.port.kind === "voice" && !want.language) return [];
  if (source.type === "stream") {
    const value = sourceValue(source, workspace.streams);
    const stream = workspace.streams.find((s) => `stream:${s.id}` === value);
    if (!stream || direct(want, stream)) return [];
  }
  const needs: Need[] = [];
  if (!want.language) {
    if (want.usePersonalLanguage || want.port.scope === "local") {
      if (!workspace.personalLanguage) needs.push({ type: "language" });
    } else {
      const s = plugin.manifest.settings?.find((s) => s.kind === "language" && !plugin.settings[s.id]);
      if (s) needs.push({ type: "setting", id: s.id, label: s.label, kind: s.kind });
    }
  }
  return [...needs, ...modelNeed(want.translate, state)];
}

/** 有没有内容正交给别人。 */
export const isSending = (w: Workspace) =>
  w.plugins.some((p) => p.requests.some((r) => r.port.scope !== "local" && r.stream !== 0));

const KINDS: Record<string, string> = { captions: "字幕", text: "文字", voice: "声音", image: "图片" };

export function kindLabel(want: Want, state: State | null): string {
  const language = state?.languages.find((l) => l.code === want.language)?.name ?? want.language ?? "";
  return language + (KINDS[want.port.kind] ?? want.port.name);
}
