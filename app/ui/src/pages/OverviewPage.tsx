import { useEffect, useMemo, useState } from "react";
import { Inbox } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { LanguageSelect } from "@/components/LanguageSelect";
import { PageHeader } from "@/components/PageHeader";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import {
  isExternalScope,
  kindLabels,
  languageLabel,
  requestRows,
  scopeLabels,
  sendingSummary,
  type RequestRow,
} from "@/lib/workspace";
import type { ProgramInfo, RequestInfo, Workspace } from "@/types";

function sourceOptions(
  workspace: Workspace,
  programs: ProgramInfo[],
  request: RequestInfo,
): Record<string, string> {
  const options: Record<string, string> = { none: "不选择来源（停止）" };
  if (request.port.kind === "captions" || request.port.kind === "voice") {
    options.microphone = "麦克风";
  }
  if (request.port.kind === "captions") {
    for (const program of programs) {
      const label = program.detail ? `${program.name} · ${program.detail}` : program.name;
      options[`program:${program.id}`] = `程序声音：${label}`;
    }
  }
  for (const stream of workspace.streams ?? []) {
    const kind = kindLabels[stream.kind] ?? stream.kind;
    const extra = stream.language ? ` · ${stream.language}` : "";
    const label = stream.microphone ? "麦克风" : stream.name;
    options[`stream:${stream.id}`] = `${label}（${kind}${extra}）`;
  }
  if (request.source && !(request.source in options)) {
    options[request.source] = "当前来源（已不可用）";
  }
  return options;
}

function RequestCard({
  row,
  programs,
  programsError,
}: {
  row: RequestRow;
  programs: ProgramInfo[];
  programsError: string;
}) {
  const { workspace, connection, callWorkspace } = useAppState();
  const [busy, setBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const { plugin, request } = row;
  const options = useMemo(
    () => (workspace ? sourceOptions(workspace, programs, request) : { none: "不选择来源" }),
    [programs, request, workspace],
  );
  const value = request.source && request.source in options ? request.source : "none";

  const changeSource = async (next: string) => {
    if (!workspace || busy) return;
    setBusy(true);
    setLocalError("");
    try {
      await callWorkspace("setRoute", {
        id: plugin.manifest.id,
        port: request.port.id,
        revision: request.revision,
        source: next === "none" ? "" : next,
      });
    } catch (err) {
      setLocalError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const state = request.problem
    ? { label: "有问题", variant: "error" as const }
    : request.pending
      ? { label: "等待确认", variant: "warning" as const }
      : request.stream !== 0
        ? { label: "已绑定", variant: "success" as const }
        : { label: "待选来源", variant: "outline" as const };

  const language = request.language
    ? languageLabel(request.language)
    : request.usePersonalLanguage
      ? "跟随个人目标语言"
      : "语种不限";

  return (
    <div
      className="flex flex-col gap-2.5 rounded-xl border p-3.5"
      data-request-plugin={plugin.manifest.id}
      data-request-port={request.port.id}
    >
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-medium text-sm">{plugin.manifest.name}</span>
        <Badge size="sm" variant="outline">
          {kindLabels[request.port.kind] ?? request.port.kind}
        </Badge>
        <span className="text-muted-foreground text-xs">
          {request.port.name}
          {request.port.scope ? ` · ${scopeLabels[request.port.scope] ?? request.port.scope}` : ""}
          {request.target ? ` → ${request.target}` : ""}
          {` · ${language}`}
        </span>
        <span className="ml-auto">
          <Badge size="sm" variant={state.variant}>
            {state.label}
          </Badge>
        </span>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Select
          disabled={busy || connection !== "connected"}
          items={options}
          onValueChange={(next) => {
            if (typeof next === "string" && next !== value) void changeSource(next);
          }}
          value={value}
        >
          <SelectTrigger className="w-full sm:w-72" aria-label="选择来源">
            <SelectValue placeholder="选择来源" />
          </SelectTrigger>
          <SelectContent>
            {Object.entries(options).map(([optionValue, label]) => (
              <SelectItem key={optionValue} value={optionValue}>
                {label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {request.port.kind === "captions" && programsError ? (
          <span className="text-muted-foreground text-xs" title={programsError}>
            程序声音不可用
          </span>
        ) : null}
        {request.profile ? (
          <span className="text-muted-foreground text-xs">模型 {request.profile}</span>
        ) : null}
        {busy ? <span className="text-muted-foreground text-xs">切换中…</span> : null}
      </div>
      {request.problem ? <p className="text-destructive-foreground text-xs">{request.problem}</p> : null}
      {request.reason && !request.problem ? (
        <p className="text-muted-foreground text-xs">{request.reason}</p>
      ) : null}
      {localError ? <p className="text-destructive-foreground text-xs">{localError}</p> : null}
    </div>
  );
}

export function OverviewPage() {
  const {
    workspace,
    connection,
    connectionMessage,
    loadPrograms,
    programs,
    programsError,
  } = useAppState();
  const rows = requestRows(workspace);
  const summary = sendingSummary(workspace);
  const externalActive = rows.some((row) => isExternalScope(row.request.port.scope) && row.request.stream !== 0);

  useEffect(() => {
    void loadPrograms();
  }, [loadPrograms]);

  return (
    <>
      <PageHeader title="信息流" />
      <div className="min-h-0 flex-1 overflow-auto px-5 py-4">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-4">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <AlertDescription>
                {connectionMessage || "Vox 后台没有运行，启动后窗口会自动重新连接。"}
              </AlertDescription>
            </Alert>
          ) : null}
          {workspace?.problem ? (
            <Alert variant="error">
              <AlertDescription>{workspace.problem}</AlertDescription>
            </Alert>
          ) : null}

          <Card>
            <CardContent className="flex flex-wrap items-center gap-x-6 gap-y-3 p-3.5">
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <span className="text-muted-foreground text-xs">外发</span>
                <Badge size="sm" title={summary.detail} variant={summary.variant}>
                  {summary.label}
                </Badge>
                <span className="text-muted-foreground text-xs">
                  {workspace?.paused ? "本机接收继续" : externalActive ? summary.detail : "当前没有外发内容"}
                </span>
              </div>
              <div className="ml-auto flex items-center gap-2">
                <span className="text-muted-foreground text-xs">目标语言</span>
                <LanguageSelect />
              </div>
            </CardContent>
          </Card>

          <section className="flex flex-col gap-2">
            <div className="flex items-center gap-2">
              <h2 className="font-medium text-sm">请求</h2>
              {rows.length > 0 ? (
                <Badge size="sm" variant="secondary">
                  {rows.length}
                </Badge>
              ) : null}
            </div>
            {rows.length === 0 ? (
              <div className="flex flex-col items-center gap-1 rounded-xl border border-dashed px-6 py-10 text-center">
                <Inbox className="size-5 text-muted-foreground" aria-hidden="true" />
                <p className="text-sm">还没有请求</p>
                <p className="text-muted-foreground text-xs">
                  启用插件后，插件的收发需求会显示在这里。
                </p>
              </div>
            ) : (
              rows.map((row) => (
                <RequestCard
                  key={`${row.plugin.manifest.id}/${row.request.port.id}/${row.request.revision}`}
                  programs={programs}
                  programsError={programsError}
                  row={row}
                />
              ))
            )}
          </section>
        </div>
      </div>
    </>
  );
}
