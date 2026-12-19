import { useMemo, useState } from "react";
import { useAppState } from "@/framework/app-state";
import { languageLabel } from "@/lib/workspace";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";

const UNSET = "__unset";

const LANGUAGES: [string, string][] = [
  ["zh", "中文"],
  ["en", "English"],
  ["ja", "日本語"],
  ["ko", "한국어"],
  ["es", "Español"],
  ["fr", "Français"],
  ["de", "Deutsch"],
  ["it", "Italiano"],
  ["pt", "Português"],
  ["ru", "Русский"],
  ["ar", "العربية"],
  ["hi", "हिन्दी"],
  ["th", "ไทย"],
  ["vi", "Tiếng Việt"],
  ["id", "Bahasa Indonesia"],
];

export function LanguageSelect({ id = "personal-language" }: { id?: string }) {
  const { workspace, connection, callWorkspace } = useAppState();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const current = workspace?.personalLanguage ?? "";

  const items = useMemo(() => {
    const result: Record<string, string> = { [UNSET]: "未设置" };
    for (const [code, label] of LANGUAGES) result[code] = label;
    if (current && !(current in result)) result[current] = languageLabel(current);
    return result;
  }, [current]);

  const change = async (next: string) => {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      await callWorkspace("setPersonalLanguage", { language: next === UNSET ? "" : next });
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex items-center gap-2">
      <Select
        disabled={!workspace || busy || connection !== "connected"}
        items={items}
        onValueChange={(next) => {
          if (typeof next === "string" && next !== (current || UNSET)) void change(next);
        }}
        value={current || UNSET}
      >
        <SelectTrigger aria-label="目标语言" className="w-48" id={id}>
          <SelectValue placeholder="选择语言" />
        </SelectTrigger>
        <SelectContent>
          {Object.entries(items).map(([value, label]) => (
            <SelectItem key={value} value={value}>
              {label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {busy ? <Spinner className="size-3.5 text-muted-foreground" /> : null}
      {error ? (
        <span className="text-destructive-foreground text-xs" role="alert">
          {error}
        </span>
      ) : null}
    </div>
  );
}
