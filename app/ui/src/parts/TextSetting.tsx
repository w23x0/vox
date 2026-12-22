import { useEffect, useState } from "react";
import { Input } from "@/components/ui/input";

// 一行文字，离开输入框或按回车时保存，不另放保存按钮。
export function TextSetting({
  label,
  value,
  placeholder,
  disabled,
  onSave,
}: {
  label: string;
  value: string;
  placeholder?: string;
  disabled?: boolean;
  onSave: (value: string) => void;
}) {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  const save = () => {
    if (draft.trim() !== value) onSave(draft.trim());
  };
  return (
    <Input
      aria-label={label}
      className="w-72"
      placeholder={placeholder}
      value={draft}
      disabled={disabled}
      onChange={(event) => setDraft(event.currentTarget.value)}
      onBlur={save}
      onKeyDown={(event) => {
        // 输入法选字时的回车不算。
        if (event.key === "Enter" && !event.nativeEvent.isComposing) event.currentTarget.blur();
        if (event.key === "Escape") setDraft(value);
      }}
    />
  );
}
