import { useAppState } from "@/framework/app-state";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";

// 从插件支持的模型里选一个。用不了的也能选，但会说明原因，比如还没填密钥。
export function ModelSelect({
  id,
  names,
  value,
  onChange,
}: {
  id: string;
  names: string[];
  value: string;
  onChange: (name: string) => void;
}) {
  const { state } = useAppState();
  const problem = (name: string) => {
    if (!state) return "";
    const model = state.models.find((item) => item.model === name);
    return model ? (model.unavailable ?? "") : "没有配置";
  };
  const items = Object.fromEntries(
    names.map((name) => [name, state?.models.find((item) => item.model === name)?.title || name]),
  );
  const current = problem(value);

  return (
    <>
      <Select
        items={items}
        onValueChange={(next) => {
          if (typeof next === "string") onChange(next);
        }}
        value={value}
      >
        <SelectTrigger className="w-full" id={id}>
          <SelectValue placeholder="选择模型" />
        </SelectTrigger>
        <SelectContent>
          {names.map((name) => (
            <SelectItem key={name} value={name}>
              {items[name]}
              {problem(name) ? <span className="text-muted-foreground"> · {problem(name)}</span> : null}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {current ? (
        <p className="text-warning-foreground text-xs" role="status">
          现在用不了：{current}
        </p>
      ) : null}
    </>
  );
}
