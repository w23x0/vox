import { cn } from "@/lib/utils";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";

// 下拉框的薄封装：给一组 {value, label} 就行。value 为 null 时显示 placeholder。
// disabled 的选项照样列出来（置灰），note 写在名字后面说明原因：让人知道这个选项存在、为什么现在选不了。
export type Option<T extends string | number> = { value: T; label: string; disabled?: boolean; note?: string };

export function Choice<T extends string | number>({
  value,
  options,
  onChange,
  placeholder,
  disabled,
  className,
}: {
  value: T | null;
  options: Option<T>[];
  onChange: (v: T) => void;
  placeholder?: string;
  disabled?: boolean;
  className?: string;
}) {
  return (
    <Select items={options} value={value} disabled={disabled} onValueChange={(v) => v !== null && onChange(v as T)}>
      <SelectTrigger className={cn("w-full", className)}>
        <SelectValue placeholder={placeholder} />
      </SelectTrigger>
      <SelectContent>
        {options.map((o) => (
          <SelectItem key={String(o.value)} value={o.value} disabled={o.disabled}>
            {o.label}
            {o.note && <span className="ml-1 text-xs text-muted-foreground">{o.note}</span>}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
