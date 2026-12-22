import { useAppState } from "@/framework/app-state";
import { Pick } from "@/parts/Pick";

export function LanguagePick({
  label,
  value,
  disabled,
  onChange,
}: {
  label: string;
  value: string;
  disabled?: boolean;
  onChange: (value: string) => void;
}) {
  const { state } = useAppState();
  const options = (state?.languages ?? []).map((item) => ({ value: item.code, label: item.name }));
  return (
    <Pick
      label={label}
      value={value}
      disabled={disabled}
      options={[{ value: "", label: "不选" }, ...options]}
      onChange={onChange}
    />
  );
}
