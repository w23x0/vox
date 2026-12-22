import { Select, SelectItem, SelectPopup, SelectTrigger, SelectValue } from "@/components/ui/select";

export type Option = { value: string; label: string };

// 单选下拉。空串也是一个正常的选项（“不选”“不接”）。
export function Pick({
  label,
  value,
  options,
  disabled,
  onOpen,
  onChange,
}: {
  label: string;
  value: string;
  options: Option[];
  disabled?: boolean;
  onOpen?: () => void;
  onChange: (value: string) => void;
}) {
  // 当前值已经不在列表里时（例如程序退出了）仍然显示它，不悄悄换成别的。
  const items = options.some((item) => item.value === value) ? options : [{ value, label: value }, ...options];
  return (
    <Select
      items={items}
      value={value}
      disabled={disabled}
      onOpenChange={(open) => open && onOpen?.()}
      onValueChange={(next) => typeof next === "string" && next !== value && onChange(next)}
    >
      <SelectTrigger aria-label={label}>
        <SelectValue />
      </SelectTrigger>
      <SelectPopup>
        {items.map((item) => (
          <SelectItem key={item.value} value={item.value}>
            {item.label}
          </SelectItem>
        ))}
      </SelectPopup>
    </Select>
  );
}
