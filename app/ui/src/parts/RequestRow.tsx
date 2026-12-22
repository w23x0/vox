import { useState } from "react";
import { Badge } from "@/components/ui/badge";
import { useAppState } from "@/framework/app-state";
import { kindName, languageName, scopeName } from "@/lib/names";
import { useAction } from "@/lib/use-action";
import { Pick, type Option } from "@/parts/Pick";
import { Problem } from "@/parts/Problem";
import type { ProgramInfo, RequestInfo, StreamInfo, Workspace } from "@/types";

function sourceOptions(request: RequestInfo, workspace: Workspace, programs: ProgramInfo[]): Option[] {
  const want = request.port.kind;
  const spoken = want === "captions" || want === "voice"; // 这两种可以由声音翻译得到
  const options: Option[] = [{ value: "", label: "不接" }];
  if (spoken) options.push({ value: "microphone", label: "麦克风" });
  // 程序的声音只能在本机翻成字幕，不把原声交出去。
  if (want === "captions") {
    for (const item of programs) options.push({ value: `program:${item.id}`, label: `${item.name} 的声音` });
  }
  // 和后台的判断一致：类型和语言都对就原样交付，是声音就能翻译，其余的接不上，不列出来。
  const usable = (stream: StreamInfo) =>
    (stream.kind === want && (!request.language || request.language === stream.language)) ||
    (spoken && stream.kind === "voice");
  for (const stream of workspace.streams.filter(usable)) {
    const from = [stream.name, stream.speaker].filter(Boolean).join(" · ");
    options.push({ value: `stream:${stream.id}`, label: `${from}（${kindName(stream.kind)}）` });
  }
  return options;
}

function statusText(request: RequestInfo, paused: boolean): string {
  if (!request.source) return "等你选来源";
  if (request.pending) return "等对方确认";
  if (!request.stream) return "准备中";
  if (paused && request.port.scope !== "local") return "已暂停发送";
  return request.model ? `进行中，用 ${request.model} 翻译` : "进行中，原样交付";
}

// 插件要的一份内容：要什么、去哪里、从哪来。
export function RequestRow({ plugin, request }: { plugin: string; request: RequestInfo }) {
  const { workspace, state, programs, programsError, loadPrograms, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [opened, setOpened] = useState(false);
  if (!workspace) return null;
  const what = [languageName(state?.languages ?? [], request.language), kindName(request.port.kind)].filter(Boolean).join("");
  const choose = (source: string) =>
    void run(() => callWorkspace("setRoute", { id: plugin, port: request.port.id, revision: request.revision, source }));
  return (
    <div className="flex flex-col gap-2 border-b py-3 last:border-b-0">
      <div className="flex items-center gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span>{request.target || request.port.name}</span>
            <Badge variant={request.port.scope === "public" ? "warning" : "outline"}>{scopeName(request.port)}</Badge>
          </div>
          <div className="text-muted-foreground text-sm">
            {what} · {statusText(request, workspace.paused)}
          </div>
        </div>
        <div className="w-64 shrink-0">
          <Pick
            label={`${request.port.name}的来源`}
            value={request.source ?? ""}
            options={sourceOptions(request, workspace, programs)}
            disabled={busy}
            onOpen={() => {
              setOpened(true);
              if (request.port.kind === "captions") void loadPrograms();
            }}
            onChange={choose}
          />
        </div>
      </div>
      <Problem text={error || request.problem || (opened && request.port.kind === "captions" ? programsError : "")} />
    </div>
  );
}
