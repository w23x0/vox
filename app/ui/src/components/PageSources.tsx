import { useState } from "react";
import { Cable } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { kindLabels } from "@/lib/workspace";
import type { PluginState, StreamInfo, ViewInfo, ViewSpec } from "@/types";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Popover, PopoverPopup, PopoverTrigger } from "@/components/ui/popover";

type SourcesProps = {
  plugin: PluginState;
  info: ViewInfo;
  spec: ViewSpec;
};

function streamDetails(stream: StreamInfo): string {
  const parts: string[] = [];
  parts.push(stream.received ? "收到的" : "本机的");
  if (stream.language) parts.push(stream.language);
  if (stream.rate) parts.push(`${stream.rate} Hz`);
  if (stream.speaker) parts.push(stream.speaker);
  if (stream.source) parts.push(stream.source);
  return parts.join(" · ");
}

function SourceChecklist({ info, spec }: SourcesProps) {
  const { workspace, viewSource } = useAppState();
  const [busyId, setBusyId] = useState<number | null>(null);
  const [error, setError] = useState("");
  const accepts = spec.accepts ?? [];
  const ref = { id: info.id, instance: info.instance, view: info.view };
  const authorized = new Set(info.streams);
  const candidates = (workspace?.streams ?? []).filter((stream) => accepts.includes(stream.kind));

  const toggle = async (stream: StreamInfo, enabled: boolean) => {
    if (busyId !== null) return;
    setBusyId(stream.id);
    setError("");
    try {
      await viewSource(ref, stream.id, enabled);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div className="flex flex-col gap-2">
      {candidates.length === 0 ? (
        <p className="text-muted-foreground text-xs">
          当前没有可接入的内容（可接收：{accepts.map((kind) => kindLabels[kind] ?? kind).join("、")}）。
        </p>
      ) : (
        candidates.map((stream) => {
          const checked = authorized.has(stream.id);
          return (
            <label
              className="flex cursor-pointer items-start gap-2 rounded-md p-1.5 hover:bg-accent"
              key={stream.id}
            >
              <Checkbox
                checked={checked}
                disabled={busyId !== null}
                onCheckedChange={(next) => void toggle(stream, Boolean(next))}
              />
              <span className="min-w-0 flex-1">
                <span className="flex flex-wrap items-center gap-1.5 text-sm">
                  <span className="truncate">{stream.name || kindLabels[stream.kind] || "内容"}</span>
                  <Badge size="sm" variant="outline">
                    {kindLabels[stream.kind] ?? stream.kind}
                  </Badge>
                </span>
                <span className="mt-0.5 block text-muted-foreground text-xs">
                  {streamDetails(stream)}
                </span>
              </span>
            </label>
          );
        })
      )}
      {error ? <p className="text-destructive-foreground text-xs">{error}</p> : null}
    </div>
  );
}

export function PageSourcesPopover({ plugin, info, spec }: SourcesProps) {
  return (
    <Popover>
      <PopoverTrigger render={<Button size="sm" variant="outline" />}>
        <Cable />
        页面来源
      </PopoverTrigger>
      <PopoverPopup align="end" className="w-96">
        <div className="flex flex-col gap-2 p-1">
          <div>
            <div className="font-medium text-sm">页面来源</div>
            <p className="mt-0.5 text-muted-foreground text-xs">选择要交给这个页面的内容，随时可以移除。</p>
          </div>
          <SourceChecklist info={info} plugin={plugin} spec={spec} />
        </div>
      </PopoverPopup>
    </Popover>
  );
}

export function PageSourcesInline({ plugin, info, spec }: SourcesProps) {
  return (
    <div className="flex flex-col gap-2">
      <SourceChecklist info={info} plugin={plugin} spec={spec} />
    </div>
  );
}
