import type { Manifest, PluginState, ViewInfo, ViewSpec, Workspace } from "@/types";

export function findPlugin(workspace: Workspace | null, id: string): PluginState | undefined {
  return workspace?.plugins.find((p) => p.manifest.id === id);
}

export function hasViewHtml(spec: ViewSpec | undefined): boolean {
  return Boolean(spec && spec.html && spec.html.trim() !== "");
}

export function pagesForPlugin(plugin: PluginState | undefined): ViewSpec[] {
  if (!plugin) return [];
  const specs = plugin.manifest.views ?? [];
  return specs.filter((spec) => hasViewHtml(spec) || (spec.accepts && spec.accepts.length > 0));
}

export function viewInfoFor(
  plugin: PluginState | undefined,
  viewId: string,
): { info: ViewInfo; spec: ViewSpec } | undefined {
  if (!plugin || !plugin.ready) return undefined;
  const spec = plugin.manifest.views?.find((v) => v.id === viewId);
  const info = plugin.views.find((v) => v.id === viewId || v.view === viewId);
  if (!spec || !info) return undefined;
  return { info, spec };
}

export function firstPluginView(plugin: PluginState | undefined): { info: ViewInfo; spec: ViewSpec } | undefined {
  for (const spec of pagesForPlugin(plugin)) {
    const found = viewInfoFor(plugin, spec.id);
    if (found) return found;
  }
  return undefined;
}

export function pluginViewSpec(plugin: PluginState | undefined, viewId: string): ViewSpec | undefined {
  return plugin?.manifest.views?.find((v) => v.id === viewId);
}

export function isExternalScope(scope: string | undefined): boolean {
  return scope === "private" || scope === "public";
}

export const kindLabels: Record<string, string> = {
  text: "文字",
  captions: "字幕",
  voice: "声音",
  image: "图片",
};

export const scopeLabels: Record<string, string> = {
  local: "仅本机",
  private: "发给指定接收者",
  public: "公共区域",
};

export const capabilityLabels: Record<string, { title: string; description: string }> = {
  models: { title: "模型", description: "使用宿主配置的识别模型，按个人额度调用。" },
  output: { title: "文字输出", description: "把文字送到剪贴板或当前窗口。" },
  notify: { title: "桌面通知", description: "在窗口关着时发送桌面通知。" },
  microphone: { title: "麦克风", description: "列出输入设备并开始/停止录音。" },
  hotkey: { title: "全局热键", description: "订阅本插件的按键动作，由桌面弹窗确认按键。" },
};

export function formatTime(value?: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

export function languageLabel(code: string | undefined): string {
  if (!code || code.trim() === "") return "未设置";
  const names: Record<string, string> = {
    zh: "中文",
    en: "英语",
    ja: "日语",
    ko: "韩语",
    es: "西班牙语",
    fr: "法语",
    de: "德语",
    ru: "俄语",
    pt: "葡萄牙语",
    it: "意大利语",
    ar: "阿拉伯语",
    th: "泰语",
    vi: "越南语",
    id: "印尼语",
  };
  return names[code] ?? code;
}

export function manifestNeedsProcess(manifest: Manifest): boolean {
  return Boolean(manifest.entry && manifest.entry.trim() !== "");
}
