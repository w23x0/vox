import { useEffect, useState, type FormEvent } from "react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { languageLabel } from "@/lib/workspace";
import { Button } from "@/components/ui/button";
import { Field, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";

// 个人目标语种是 Vox 宿主全局设置；插件自己的语种在插件设置里，各自独立。
export function LanguageField() {
  const { workspace, callWorkspace } = useAppState();
  const current = workspace?.personalLanguage ?? "";
  const [draft, setDraft] = useState(current);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setDraft(current);
  }, [current]);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      await callWorkspace("setPersonalLanguage", { language: draft.trim().toLowerCase() });
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form className="w-full" onSubmit={(event) => void submit(event)}>
      <Field>
        <FieldLabel htmlFor="personal-language">个人目标语种</FieldLabel>
        <div className="flex w-full gap-2">
          <Input
            id="personal-language"
            autoComplete="off"
            placeholder="如 zh、en、ja；留空清除"
            value={draft}
            onChange={(event) => setDraft(event.target.value)}
          />
          <Button disabled={draft.trim().toLowerCase() === current} loading={busy} type="submit">
            保存
          </Button>
        </div>
        <FieldDescription>
          当前：{languageLabel(current)}。只影响请求按本机个人目标语种处理的结果，不改变插件自己的设置。
        </FieldDescription>
        {error ? <p className="text-destructive-foreground text-xs">{error}</p> : null}
      </Field>
    </form>
  );
}
