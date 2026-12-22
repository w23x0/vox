import { AppWindowIcon, CaptionsIcon, ChevronDownIcon, CircleDashedIcon, ImageIcon, MicIcon, TextIcon, Volume2Icon } from "lucide-react";
import { useEffect, useState } from "react";
import {
  Combobox,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxList,
  ComboboxPopup,
  ComboboxTrigger,
  ComboboxValue,
} from "@/components/ui/combobox";
import {
  Select,
  SelectButton,
  SelectGroup,
  SelectGroupLabel,
  SelectItem,
  SelectPopup,
  SelectPrimitive,
  SelectSeparator,
} from "@/components/ui/select";
import { useAppState } from "@/framework/app-state";
import {
  programChoice,
  sourceLabel,
  sourceValue,
  streamChoices,
  takesMicrophone,
  takesPrograms,
  type Choice,
  type Source,
  type Want,
} from "@/framework/sources";
import { cn } from "@/lib/utils";
import type { RequestInfo } from "@/types";

/** T3 Code 输入框里那种控件：平时只是一行字，指上去才有底色。 */
export const quietControl =
  "inline-flex h-8 min-w-0 cursor-pointer select-none items-center gap-1.5 rounded-lg px-2 font-medium text-sm outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring data-disabled:pointer-events-none data-disabled:opacity-64 data-pressed:bg-accent data-popup-open:bg-accent [&_svg]:size-4 [&_svg]:shrink-0 [&_svg]:text-muted-foreground";

export function SourceIcon({ source }: { source: Source }) {
  if (source.type === "microphone") return <MicIcon />;
  if (source.type === "program") return <AppWindowIcon />;
  if (source.type === "none") return <CircleDashedIcon />;
  return <KindIcon kind={source.kind} />;
}

export function KindIcon({ kind }: { kind: string }) {
  if (kind === "captions") return <CaptionsIcon />;
  if (kind === "voice") return <Volume2Icon />;
  if (kind === "image") return <ImageIcon />;
  return <TextIcon />;
}

/** 选一份内容从哪来。列出来的都是现在就能接的，打开时一直保持最新。 */
export function SourceSelect({
  owner,
  want,
  source,
  optional,
  asking,
  disabled,
  className,
  onPick,
}: {
  owner: string;
  want: Want & Partial<RequestInfo>;
  source: Source | null;
  optional: boolean;
  /** 正等用户选这一样，直接打开。 */
  asking?: boolean;
  disabled?: boolean;
  className?: string;
  onPick: (source: Source) => void;
}) {
  const { workspace, programs, programsError, loadPrograms } = useAppState();
  const [open, setOpen] = useState(false);
  const withPrograms = takesPrograms(want);

  useEffect(() => {
    if (asking) setOpen(true);
  }, [asking]);

  useEffect(() => {
    if (!open || !withPrograms) return;
    void loadPrograms();
    const timer = setInterval(() => void loadPrograms(), 1500);
    return () => clearInterval(timer);
  }, [open, withPrograms, loadPrograms]);

  const streams = workspace?.streams ?? [];
  const main: Choice[] = takesMicrophone(want) ? [{ value: "microphone", label: "麦克风", source: { type: "microphone" } }] : [];
  main.push(...streamChoices(want, owner, streams));
  const found = source && (source.type === "none" ? "none" : sourceValue(source, streams));
  // 记着的那份现在不在，或者不合这次的要求，就当还没选。
  const value = source?.type === "stream" && !main.some((c) => c.value === found) ? null : found;
  const sounding = withPrograms ? programs.map(programChoice) : [];
  // 上次选的程序现在没出声，也留在单子里。
  if (source?.type === "program" && !sounding.some((c) => c.value === value)) {
    sounding.unshift({ value: `program:${source.id}`, label: source.name, source });
  }
  const none: Choice = { value: "none", label: "先不接", source: { type: "none" } };
  const all = [...main, ...sounding, none];
  const shown = value === null ? null : source;

  return (
    <Select
      disabled={disabled}
      onOpenChange={setOpen}
      onValueChange={(next) => {
        const choice = all.find((c) => c.value === next);
        if (choice) onPick(choice.source);
      }}
      open={open}
      value={value}
    >
      <SelectPrimitive.Trigger aria-label="来源" className={cn(quietControl, className)}>
        {shown ? <SourceIcon source={shown} /> : null}
        <span className={cn("truncate", !shown && "text-muted-foreground")}>{shown ? sourceLabel(shown) : "选择来源"}</span>
        <ChevronDownIcon className="size-3.5!" />
      </SelectPrimitive.Trigger>
      <SelectPopup alignItemWithTrigger={false} className="max-w-96 min-w-56">
        {main.map((c) => (
          <SourceItem choice={c} key={c.value} />
        ))}
        {withPrograms ? (
          <SelectGroup>
            <SelectGroupLabel>{sounding.length ? "正在出声的程序" : programsError ? "找不到正在出声的程序" : "没有程序在出声"}</SelectGroupLabel>
            {sounding.map((c) => (
              <SourceItem choice={c} key={c.value} />
            ))}
          </SelectGroup>
        ) : null}
        {!main.length && !withPrograms && !optional ? <SelectGroupLabel>现在没有能接的内容</SelectGroupLabel> : null}
        {optional ? (
          <>
            {main.length || withPrograms ? <SelectSeparator /> : null}
            <SourceItem choice={none} />
          </>
        ) : null}
      </SelectPopup>
    </Select>
  );
}

function SourceItem({ choice }: { choice: Choice }) {
  return (
    <SelectItem value={choice.value}>
      <span className="flex min-w-0 items-center gap-2 [&_svg]:text-muted-foreground">
        <SourceIcon source={choice.source} />
        <span className="truncate">{choice.label}</span>
        {choice.detail && choice.detail !== choice.label ? (
          <span className="min-w-0 flex-1 truncate text-muted-foreground text-xs">{choice.detail}</span>
        ) : null}
      </span>
    </SelectItem>
  );
}

/** 语言很多，要能打字找。empty 是允许不选时那一项的说法。 */
export function LanguageSelect({
  value,
  onChange,
  empty,
  invalid,
  className,
}: {
  value: string;
  onChange: (code: string) => void;
  empty?: string;
  invalid?: boolean;
  className?: string;
}) {
  const { state } = useAppState();
  const items = (state?.languages ?? []).map((l) => ({ value: l.code, label: l.name }));
  if (value && !items.some((i) => i.value === value)) items.unshift({ value, label: value });
  if (empty) items.unshift({ value: "", label: empty });
  return (
    <Combobox
      items={items}
      onValueChange={(item) => item && onChange(item.value)}
      value={items.find((i) => i.value === value) ?? null}
    >
      <ComboboxTrigger render={<SelectButton aria-invalid={invalid || undefined} aria-label="语言" className={className} />}>
        <ComboboxValue placeholder="选择语言" />
      </ComboboxTrigger>
      <ComboboxPopup aria-label="语言">
        <div className="border-b p-2">
          <ComboboxInput placeholder="搜索" showTrigger={false} />
        </div>
        <ComboboxEmpty>没有找到</ComboboxEmpty>
        <ComboboxList>
          {(item: { value: string; label: string }) => (
            <ComboboxItem key={item.value} value={item}>
              {item.label}
            </ComboboxItem>
          )}
        </ComboboxList>
      </ComboboxPopup>
    </Combobox>
  );
}
