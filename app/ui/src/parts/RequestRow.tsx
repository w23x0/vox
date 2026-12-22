import { useState } from "react";
import { useAppState } from "@/framework/app-state";
import { kindName, languageName, scopeName } from "@/lib/names";
import { useAction } from "@/lib/use-action";
import { Problem, Row } from "@/parts/layout";
import { Pick, type Option } from "@/parts/Pick";
import type { PluginState, ProgramInfo, RequestInfo, StreamInfo, Workspace } from "@/types";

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
    options.push({ value: `stream:${stream.id}`, label: [stream.name, stream.speaker].filter(Boolean).join(" · ") });
  }
  return options;
}

function statusText(request: RequestInfo, paused: boolean): string {
  if (!request.source) return "";
  if (request.pending) return "等对方确认";
  if (!request.stream) return "准备中";
  if (paused && request.port.scope !== "local") return "已暂停";
  return request.model ? "翻译中" : "进行中";
}

// 插件要的一份内容：去哪里、要什么、从哪来。
export function RequestRow({ plugin, request, named }: { plugin: PluginState; request: RequestInfo; named?: boolean }) {
  const { workspace, state, programs, programsError, loadPrograms, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [opened, setOpened] = useState(false);
  if (!workspace) return null;
  const hears = request.port.kind === "captions"; // 只有字幕能从程序的声音来
  const what = languageName(state?.languages ?? [], request.language) + kindName(request.port.kind);
  const note = [named ? plugin.manifest.name : "", what, scopeName(request.port), statusText(request, workspace.paused)];
  return (
    <Row
      title={request.target || request.port.name}
      note={note.filter(Boolean).join(" · ")}
      below={<Problem text={error || request.problem || (opened && hears ? programsError : "")} />}
    >
      <Pick
        label={`${request.port.name}的来源`}
        value={request.source ?? ""}
        options={sourceOptions(request, workspace, programs)}
        disabled={busy}
        onOpen={() => {
          setOpened(true);
          if (hears) void loadPrograms();
        }}
        onChange={(source) => {
          setOpened(false);
          void run(() =>
            callWorkspace("setRoute", {
              id: plugin.manifest.id,
              port: request.port.id,
              revision: request.revision,
              source,
            }),
          );
        }}
      />
    </Row>
  );
}
