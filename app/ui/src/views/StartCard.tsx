import { ArrowRightIcon } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAppState } from "@/framework/app-state";
import { kindLabel, needKey, type Need, type Want } from "@/framework/sources";
import { isFixed, usePluginUse, type PluginUse } from "@/framework/use";
import { cn } from "@/lib/utils";
import { LanguageSelect, SourceSelect } from "@/views/controls";
import type { PluginState, RequestInfo } from "@/types";

/** 从哪来、给谁、开始。缺了什么就在这里长出一格，补完还是按同一个开始。 */
export function StartCard({ plugin, use, className }: { plugin: PluginState; use: PluginUse; className?: string }) {
  const { start, stop } = usePluginUse();
  const id = plugin.manifest.id;
  const { draft, rows, starting } = use;
  const slow = useSlow(starting);
  const error = draft.error || (starting ? "" : rows.find((r) => r.problem)?.problem || (use.live ? "" : plugin.problem));
  const bare = !rows.length && !draft.needs.length;

  const size = bare ? "lg" : "default";
  const button =
    slow && !use.live ? (
      <Button className={cn(bare && "min-w-24")} onClick={() => void stop(id)} size={size} variant="outline">
        取消
      </Button>
    ) : (
      <Button className={cn(bare && "min-w-24")} loading={starting} size={size} type="submit">
        开始
      </Button>
    );

  return (
    <form
      className={cn("flex w-full flex-col gap-3", bare && "items-center", className)}
      onSubmit={(e) => {
        e.preventDefault();
        void start(id);
      }}
    >
      {bare ? (
        button
      ) : (
        <div className="rounded-2xl border bg-card p-2 shadow-xs/5">
          {draft.needs.length ? (
            <div className="flex flex-col gap-2 p-2 pb-3">
              {draft.needs.map((need, i) => (
                <NeedField autoFocus={i === 0} draft={draft} id={id} key={needKey(need)} need={need} />
              ))}
            </div>
          ) : null}
          <div className="flex items-end gap-3">
            <div className="flex min-w-0 flex-1 flex-col">
              {rows.map((want) => (
                <Row disabled={starting} key={want.port.id} plugin={plugin} use={use} want={want} />
              ))}
            </div>
            {button}
          </div>
        </div>
      )}
      {error ? (
        <p className={cn("wrap-anywhere px-4 text-destructive-foreground text-sm", !use.live && "text-center")}>{error}</p>
      ) : null}
    </form>
  );
}

function Row({ plugin, use, want, disabled }: { plugin: PluginState; use: PluginUse; want: Want; disabled: boolean }) {
  const { pick, sourceOf } = usePluginUse();
  const id = plugin.manifest.id;
  return (
    <div className="flex h-8 min-w-0 items-center gap-1">
      <SourceSelect
        asking={use.draft.ask === want.port.id}
        className="max-w-[60%] shrink-0"
        disabled={disabled}
        onPick={(source) => pick(id, want, source)}
        optional={canSkip(plugin, use.rows.length)}
        owner={id}
        source={sourceOf(id, want)}
        want={want}
      />
      <Target detailed={use.rows.length > 1 || !isFixed(plugin, want)} want={want} />
    </div>
  );
}

/** 不接任何内容也有用的，才能先不接。 */
export const canSkip = (plugin: PluginState, count: number) => Boolean(plugin.manifest.views?.length) || count > 1;

export function Target({ want, detailed }: { want: Want & Partial<RequestInfo>; detailed: boolean }) {
  const { state } = useAppState();
  return (
    <span className="flex min-w-0 items-center gap-2 text-muted-foreground text-sm">
      <ArrowRightIcon aria-label="交给" className="size-4 shrink-0 opacity-64" />
      <span className="truncate" title={want.target}>
        {want.target}
      </span>
      {detailed ? <span className="shrink-0 opacity-72">{kindLabel(want, state)}</span> : null}
      {want.pending ? <span className="shrink-0 opacity-72">等对方确认</span> : null}
    </span>
  );
}

function NeedField({ id, need, draft, autoFocus }: { id: string; need: Need; draft: PluginUse["draft"]; autoFocus: boolean }) {
  const { fill } = usePluginUse();
  const value = draft.values[needKey(need)] ?? "";
  const invalid = draft.incomplete && !value.trim();
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (autoFocus) input.current?.focus();
  }, [autoFocus]);

  const label = need.type === "setting" ? need.label : need.type === "language" ? "我的语言" : `${need.name}密钥`;
  return (
    // 语言是个弹出列表，不能包在 label 里，点选会再触发一次。
    <div className="grid grid-cols-[minmax(0,2fr)_minmax(0,3fr)] items-center gap-3">
      <span className="truncate text-sm" id={`need-${needKey(need)}`} title={label}>
        {label}
      </span>
      {need.type === "language" || (need.type === "setting" && need.kind === "language") ? (
        <LanguageSelect invalid={invalid} onChange={(code) => fill(id, need, code)} value={value} />
      ) : (
        <Input
          aria-invalid={invalid || undefined}
          aria-labelledby={`need-${needKey(need)}`}
          autoComplete="off"
          nativeInput
          onChange={(e) => fill(id, need, e.target.value)}
          placeholder={need.type === "setting" ? need.hint : undefined}
          ref={input}
          spellCheck={false}
          type={need.type === "key" ? "password" : "text"}
          value={value}
        />
      )}
    </div>
  );
}

/** 等得久了才给取消，平时一闪而过，不换按钮。 */
function useSlow(busy: boolean): boolean {
  const [slow, setSlow] = useState(false);
  useEffect(() => {
    setSlow(false);
    if (!busy) return;
    const timer = setTimeout(() => setSlow(true), 1500);
    return () => clearTimeout(timer);
  }, [busy]);
  return slow;
}
