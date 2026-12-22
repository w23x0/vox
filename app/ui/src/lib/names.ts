import type { LanguageInfo, Port } from "@/types";

const KINDS: Record<string, string> = { text: "文字", captions: "字幕", voice: "语音", image: "图片" };
const SCOPES: Record<string, string> = { local: "只在本机", private: "发给指定的人", public: "公开" };

export function kindName(kind: string): string {
  return KINDS[kind] ?? kind;
}

export function scopeName(port: Port): string {
  return SCOPES[port.scope ?? ""] ?? "";
}

export function languageName(languages: LanguageInfo[], code: string | undefined): string {
  if (!code) return "";
  return languages.find((item) => item.code === code)?.name ?? code;
}
