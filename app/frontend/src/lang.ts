// 语种和模型能力的判断，和 Go 的 pipeline.Why / contract.LiveTranslate 一一对应。
// 界面据此把做不到的选项置灰、写明原因；真正开始时 Go 还会再判断一次（pipeline.Pick），以那边为准。
import type { LiveTranslate } from "../bindings/github.com/w23x0/Vox/contract/models";
import type { Language, Model } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";

export const AUTO = "auto";
const isAuto = (lang: string) => lang === "" || lang === AUTO;

// captionsOnly = 流水线只开字幕：能只出文字的模型换用只出文字的语种表（和 Go 的 contract.LiveTranslate.CanTarget 一致）。
export function canTarget(t: LiveTranslate | null | undefined, lang: string, captionsOnly: boolean) {
  if (!t) return false;
  const list = captionsOnly && t.text_only && t.text_targets?.length ? t.text_targets : t.targets;
  return !list?.length || list.includes(lang);
}

// textOnly 和 Go 的 pipeline.TextOnly 一致：只开字幕、且模型能只出文字时，模型不生成译音。
export const textOnly = (m: Model, audio: boolean) => !audio && !!m.translate?.text_only;

export function canSource(t: LiveTranslate | null | undefined, lang: string) {
  if (!t) return false;
  if (isAuto(lang)) return t.auto_source;
  return !!t.any_source || (t.sources ?? []).includes(lang);
}

export type Names = (code: string) => string;

export function makeNames(langs: Language[]): Names {
  const m = new Map(langs.map((l) => [l.code, l.name]));
  return (code) => (isAuto(code) ? "自动识别" : (m.get(code) ?? code));
}

// why 说明模型为什么做不到这对语种，做得到返回空串。
export function why(t: LiveTranslate | null | undefined, src: string, dst: string, captionsOnly: boolean, name: Names): string {
  if (!t) return "没有声明实时翻译能力";
  if (!canSource(t, src)) {
    if (isAuto(src)) return "不能自动识别源语种";
    if (!t.any_source && !t.sources?.length) return "只能自动识别源语种";
    return `不支持源语种${name(src)}`;
  }
  if (!canTarget(t, dst, captionsOnly)) {
    if (!captionsOnly && t.text_only && canTarget(t, dst, true)) return `只有关掉声音输出、只开字幕时才能译成${name(dst)}`;
    return `不支持译成${name(dst)}`;
  }
  return "";
}

export const usable = (models: Model[]) => models.filter((m) => !m.unavailable);

// modelLabel 是「渠道名 / 模型名」，和 Go 的 pipeline.Model.Label 一致：同一个模型挂在两个渠道下时靠它分清。
export const modelLabel = (m: Model) => (m.channel ? `${m.channel} / ${m.title}` : m.title);

// noAudioOut 和 Go 的 errNoAudioOut 一致：开着声音输出时，模型还得出译音。
export const noAudioOut = "不出译音，只能关掉声音输出、只开字幕";

// whyModel 说明模型在这条流水线上为什么用不了（语种、声音输出），用得了返回空串。
export function whyModel(m: Model, src: string, dst: string, audio: boolean, name: Names): string {
  return why(m.translate, src, dst, !audio, name) || (audio && !m.audioOut ? noAudioOut : "");
}

// autoPick 和 Go 的 Pick（不指定模型时）一样：按顺序取第一个做得到的。audio = 流水线开着声音输出。
export function autoPick(models: Model[], src: string, dst: string, audio: boolean, name: Names): Model | undefined {
  return usable(models).find((m) => !whyModel(m, src, dst, audio, name));
}

// codes 把一组语种代码按显示名表的顺序排好，表里没有的放最后。
function ordered(codes: Set<string>, langs: Language[]): string[] {
  const known = langs.map((l) => l.code).filter((c) => codes.has(c));
  const rest = [...codes].filter((c) => !known.includes(c)).sort();
  return [...known, ...rest];
}

// targetUniverse / sourceUniverse 是下拉框里列哪些语种：所有可用模型能做的并集（目标语种含只出文字时多出来的，
// 做不到的由 canTarget 置灰并写明原因）。
// 有模型没公布列表（任意语种）时，退回 App 的常用语种表。一个可用模型都没有时也列常用语种表（全部置灰）。
export function targetUniverse(models: Model[], langs: Language[]): string[] {
  const ms = usable(models);
  if (ms.length === 0 || ms.some((m) => !m.translate?.targets?.length)) return langs.map((l) => l.code);
  return ordered(new Set(ms.flatMap((m) => [...(m.translate?.targets ?? []), ...(m.translate?.text_targets ?? [])])), langs);
}

export function sourceUniverse(models: Model[], langs: Language[]): string[] {
  const ms = usable(models);
  if (ms.length === 0 || ms.some((m) => m.translate?.any_source)) return [AUTO, ...langs.map((l) => l.code)];
  return [AUTO, ...ordered(new Set(ms.flatMap((m) => m.translate?.sources ?? [])), langs)];
}
