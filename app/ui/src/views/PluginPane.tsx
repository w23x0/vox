import { ArrowRightIcon, ChevronDownIcon } from "lucide-react";
import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Menu, MenuCheckboxItem, MenuPopup, MenuTrigger } from "@/components/ui/menu";
import { Popover, PopoverPopup, PopoverTrigger } from "@/components/ui/popover";
import { SegmentedControl, SegmentedControlItem } from "@/components/ui/segmented-control";
import { toastManager } from "@/components/ui/toast";
import { errorMessage, useAppState } from "@/framework/app-state";
import { sourceLabel, sourceValue, streamSource, type Source } from "@/framework/sources";
import { isFixed, usePluginUse, type PluginUse } from "@/framework/use";
import { cn } from "@/lib/utils";
import { KindIcon, quietControl, SourceSelect } from "@/views/controls";
import { Feed } from "@/views/Feed";
import { PluginMenu } from "@/views/PluginMenu";
import { PluginPage } from "@/views/PluginPage";
import { canSkip, StartCard, Target } from "@/views/StartCard";
import type { PluginState, RequestInfo, ViewInfo, ViewSpec } from "@/types";

/** 右边只有两种样子：没在用时是开始，在用时是插件自己的内容。 */
export function PluginPane({ plugin }: { plugin: PluginState }) {
  const { workspace } = useAppState();
  const { look, stop } = usePluginUse();
  const use = look(plugin);
  const id = plugin.manifest.id;
  const specs = plugin.manifest.views ?? [];
  const [viewID, setViewID] = useState("");
  const spec = specs.find((v) => v.id === viewID) ?? specs[0];
  const view = plugin.views.find((v) => v.view === spec?.id);

  if (!use.live) {
    return (
      <>
        <header className="vox-drag h-13 shrink-0" />
        <div className="flex min-h-0 flex-1 flex-col items-center overflow-y-auto px-8">
          {/* 上下留白 2:3，视觉上比正中更稳。 */}
          <div className="flex w-full max-w-xl shrink-0 flex-col items-center gap-6 pt-[26vh] pb-8">
            <PluginMenu large plugin={plugin} />
            <StartCard plugin={plugin} use={use} />
          </div>
        </div>
      </>
    );
  }

  return (
    <>
      <header className="vox-drag vox-titlebar flex h-13 shrink-0 items-center gap-3 ps-4">
        <div className="vox-no-drag flex min-w-0 items-center gap-3">
          <PluginMenu plugin={plugin} />
          {plugin.status ? <span className="truncate text-muted-foreground text-sm">{plugin.status}</span> : null}
          {specs.length > 1 ? (
            <SegmentedControl size="sm">
              {specs.map((v) => (
                <SegmentedControlItem
                  aria-current={v.id === spec.id ? "page" : undefined}
                  key={v.id}
                  onClick={() => setViewID(v.id)}
                >
                  {v.name}
                </SegmentedControlItem>
              ))}
            </SegmentedControl>
          ) : null}
        </div>
        <div className="vox-no-drag ms-auto flex min-w-0 shrink-0 items-center gap-2">
          {spec?.accepts?.length && view ? <ViewSources spec={spec} view={view} /> : null}
          {specs.length ? <Sources plugin={plugin} use={use} /> : null}
          <Button onClick={() => void stop(id)} size="sm" variant="destructive-outline">
            停止
          </Button>
        </div>
      </header>
      {use.rows.length ? (
        <div className="shrink-0 px-6 pt-1 pb-4">
          <StartCard className="mx-auto max-w-3xl" plugin={plugin} use={use} />
        </div>
      ) : null}
      {view ? (
        <PluginPage key={`${view.id}/${view.instance}/${view.view}`} spec={spec} view={view} />
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <div className="mx-auto flex w-full max-w-3xl flex-col gap-8 px-6 py-6">
            {use.settled.map((r) => (
              <section className="flex flex-col gap-3" key={r.port.id}>
                <div className="-ms-2 flex min-w-0 items-center gap-1">
                  <LiveSource plugin={plugin} request={r} skippable={canSkip(plugin, plugin.requests.length)} />
                  <Target detailed={use.settled.length > 1} want={r} />
                </div>
                <div className={cn(workspace?.paused && r.port.scope !== "local" && "opacity-50")}>
                  <Feed id={id} port={r.port.id} stream={r.stream} />
                </div>
              </section>
            ))}
          </div>
        </div>
      )}
    </>
  );
}

/** 有自己页面的插件，来源收在标题栏里。只有固定的一份就直接换，给别人的还要看得出给了谁。 */
function Sources({ plugin, use }: { plugin: PluginState; use: PluginUse }) {
  const settled = use.settled.filter((r) => !use.rows.some((row) => row.port.id === r.port.id));
  if (!settled.length) return null;
  if (settled.length === 1 && isFixed(plugin, settled[0])) return <LiveSource className="max-w-60" plugin={plugin} request={settled[0]} skippable />;
  return (
    <Popover>
      <PopoverTrigger className={cn(quietControl, "max-w-80")}>
        <ArrowRightIcon aria-label="交给" />
        <span className="truncate">{settled.map((r) => r.target).join("、")}</span>
        <ChevronDownIcon className="size-3.5!" />
      </PopoverTrigger>
      <PopoverPopup align="end" className="w-md max-w-[90vw]">
        <div className="-m-2 flex flex-col">
          {settled.map((r) => (
            <div className="flex h-9 min-w-0 items-center gap-1" key={r.port.id}>
              <LiveSource className="max-w-[50%] shrink-0" plugin={plugin} request={r} skippable />
              <Target detailed want={r} />
            </div>
          ))}
        </div>
      </PopoverPopup>
    </Popover>
  );
}

function LiveSource({
  plugin,
  request,
  skippable,
  className,
}: {
  plugin: PluginState;
  request: RequestInfo;
  skippable: boolean;
  className?: string;
}) {
  const { workspace } = useAppState();
  const { change, sourceOf } = usePluginUse();
  const id = plugin.manifest.id;
  return (
    <SourceSelect
      className={className}
      onPick={(source) => change(id, request, source)}
      optional={skippable}
      owner={id}
      source={actual(request, sourceOf(id, request), workspace?.streams ?? [])}
      want={request}
    />
  );
}

/** 正接着的来源以后台说的为准，记下的只用来补上名字。 */
function actual(r: RequestInfo, remembered: Source | null, streams: Parameters<typeof sourceValue>[1]): Source | null {
  if (r.pending) return remembered;
  if (!r.source) return null;
  if (remembered && sourceValue(remembered, streams) === r.source) return remembered;
  if (r.source === "microphone") return { type: "microphone" };
  if (r.source.startsWith("program:")) {
    const program = r.source.slice("program:".length);
    return { type: "program", id: program, name: program };
  }
  const stream = streams.find((s) => `stream:${s.id}` === r.source);
  return stream ? streamSource(stream) : null;
}

/** 能同时看好几路的页面，逐路勾选。只在本机看，点了就接。 */
function ViewSources({ spec, view }: { spec: ViewSpec; view: ViewInfo }) {
  const { workspace, viewSource } = useAppState();
  const choices = (workspace?.streams ?? []).filter((s) => spec.accepts?.includes(s.kind));
  const on = choices.filter((s) => view.streams.includes(s.id));
  return (
    <Menu>
      <MenuTrigger className={cn(quietControl, "max-w-60")}>
        <span className="truncate">{on.length > 1 ? `${on.length} 份内容` : on.length ? sourceLabel(streamSource(on[0])) : "选择内容"}</span>
        <ChevronDownIcon className="size-3.5!" />
      </MenuTrigger>
      <MenuPopup align="end" className="min-w-56">
        {choices.length ? null : <p className="px-2 py-1.5 text-muted-foreground text-sm">现在没有能接的内容</p>}
        {choices.map((s) => (
          <MenuCheckboxItem
            checked={view.streams.includes(s.id)}
            key={s.id}
            onCheckedChange={(checked) => {
              viewSource({ id: view.id, instance: view.instance, view: view.view }, s.id, checked).catch((err) =>
                toastManager.add({ type: "error", title: errorMessage(err) }),
              );
            }}
          >
            <span className="flex items-center gap-2 [&_svg]:text-muted-foreground">
              <KindIcon kind={s.kind} />
              {sourceLabel(streamSource(s))}
            </span>
          </MenuCheckboxItem>
        ))}
      </MenuPopup>
    </Menu>
  );
}
