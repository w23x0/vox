import { useEffect, useMemo, useState } from "react";
import { Inbox, Pause, Play, Radio } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { LanguageField } from "@/components/LanguageField";
import { PageHeader } from "@/components/PageHeader";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from "@/components/ui/empty";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import {
  isExternalScope,
  kindLabels,
  languageLabel,
  scopeLabels,
} from "@/lib/workspace";
import type { PluginState, RequestInfo, Workspace } from "@/types";

type RequestRow = {
  plugin: PluginState;
  request: RequestInfo;
};

function requestRows(workspace: Workspace | null): RequestRow[] {
  const rows: RequestRow[] = [];
  for (const plugin of workspace?.plugins ?? []) {
    for (const request of plugin.requests ?? []) rows.push({ plugin, request });
  }
  return rows;
}

function sourceOptions(
  workspace: Workspace,
  programs: { id: string; name: string; detail?: string }[],
  request: RequestInfo,
): Record<string, string> {
  const options: Record<string, string> = { none: "未选择来源（停止）" };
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
    options[`stream:${stream.id}`] = `已有内容：${label}（#${stream.id} ${kind}${extra}）`;
  }
  return options;
}

function RequestCard({ row, programs }: { row: RequestRow; programs: { id: string; name: string; detail?: string }[] }) {
  const { workspace, callWorkspace } = useAppState();
  const [busy, setBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const { plugin, request } = row;
  const options = useMemo(
    () => (workspace ? sourceOptions(workspace, programs, request) : { none: "未选择来源" }),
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

  const state =
    request.problem
      ? { label: "有问题", variant: "error" as const }
      : request.pending
        ? { label: "等待确认", variant: "warning" as const }
        : request.stream !== 0
          ? { label: "已绑定", variant: "success" as const }
          : { label: "待选来源", variant: "outline" as const };

  return (
    <div className="flex flex-col gap-3 rounded-xl border p-4" data-request-plugin={plugin.manifest.id} data-request-port={request.port.id}>
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-sm">{plugin.manifest.name}</span>
            <Badge size="sm" variant="outline">
              {kindLabels[request.port.kind] ?? request.port.kind}
            </Badge>
            <Badge size="sm" variant={isExternalScope(request.port.scope) ? "info" : "secondary"}>
              {request.port.name}
              {request.port.scope ? ` · ${scopeLabels[request.port.scope] ?? request.port.scope}` : ""}
            </Badge>
          </div>
          <p className="mt-1 text-muted-foreground text-xs">
            目标：{request.target || "未指定"}
            {request.language
              ? ` · 语种 ${languageLabel(request.language)}`
              : request.usePersonalLanguage
                ? " · 使用个人目标语种"
                : " · 语种跟随请求"}
            {request.profile ? ` · 模型 ${request.profile}` : ""}
          </p>
        </div>
        <Badge size="sm" variant={state.variant}>
          {state.label}
        </Badge>
      </div>
      {request.reason ? <p className="text-muted-foreground text-xs">{request.reason}</p> : null}
      {request.problem ? <p className="text-destructive-foreground text-xs">{request.problem}</p> : null}
      <div className="flex flex-wrap items-center gap-2">
        <Select
          disabled={busy}
          items={options}
          value={value}
          onValueChange={(next) => {
            if (typeof next === "string") void changeSource(next);
          }}
        >
          <SelectTrigger className="w-full sm:w-72" aria-label="选择来源">
            <SelectValue placeholder="未选择来源" />
          </SelectTrigger>
          <SelectContent>
            {Object.entries(options).map(([optionValue, label]) => (
              <SelectItem key={optionValue} value={optionValue}>
                {label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {busy ? <span className="text-muted-foreground text-xs">正在切换…</span> : null}
      </div>
      {localError ? <p className="text-destructive-foreground text-xs">{localError}</p> : null}
    </div>
  );
}

export function OverviewPage() {
  const {
    workspace,
    connection,
    connectionMessage,
    callWorkspace,
    loadPrograms,
    programs,
    programsError,
    refreshWorkspace,
  } = useAppState();
  const [busy, setBusy] = useState(false);
  const rows = requestRows(workspace);
  const externalCount = rows.filter((row) => isExternalScope(row.request.port.scope)).length;

  useEffect(() => {
    void loadPrograms();
  }, [loadPrograms]);

  useEffect(() => {
    if (connection === "connected") void refreshWorkspace().catch(() => undefined);
  }, [connection, refreshWorkspace]);

  const togglePause = async () => {
    if (!workspace || busy) return;
    setBusy(true);
    try {
      await callWorkspace("pauseSending", { paused: !workspace.paused });
    } catch {
      // 错误显示在页面和侧栏提示里
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <PageHeader
        description="Vox 按用户选择参与的插件、能力、来源和去向组织信息流；这里只展示当前会话里的请求。"
        title="信息流"
      />
      <div className="min-h-0 flex-1 overflow-auto p-6">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-6">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <Radio />
              <AlertTitle>voxd 未连接</AlertTitle>
              <AlertDescription>
                <p>{connectionMessage || "请先在另一个终端启动 voxd；窗口会自动重连。"}</p>
              </AlertDescription>
            </Alert>
          ) : null}
          {workspace?.problem ? (
            <Alert variant="error">
              <AlertTitle>插件配置有问题</AlertTitle>
              <AlertDescription>
                <p>{workspace.problem}</p>
              </AlertDescription>
            </Alert>
          ) : null}

          <div className="grid gap-4 md:grid-cols-2">
            <Card>
              <CardHeader>
                <CardTitle>发送与暂停</CardTitle>
                <CardDescription>暂停只停对外发送；本机接收、插件本机处理和查看继续。</CardDescription>
              </CardHeader>
              <CardContent className="flex flex-col gap-4">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge variant={workspace?.paused ? "warning" : "success"}>
                    {workspace?.paused ? "外发已暂停" : "正在外发"}
                  </Badge>
                  <span className="text-muted-foreground text-sm">
                    当前有 {externalCount} 项可外发请求；本机请求不受暂停影响。
                  </span>
                </div>
                <div>
                  <Button
                    disabled={!workspace || connection !== "connected"}
                    loading={busy}
                    onClick={() => void togglePause()}
                    variant={workspace?.paused ? "default" : "outline"}
                  >
                    {workspace?.paused ? <Play /> : <Pause />}
                    {workspace?.paused ? "恢复发送" : "暂停发送"}
                  </Button>
                </div>
              </CardContent>
            </Card>
            <Card>
              <CardHeader>
                <CardTitle>目标语言</CardTitle>
                <CardDescription>个人端唯一的全局偏好；要不要译音或译文由各插件分别决定。</CardDescription>
              </CardHeader>
              <CardContent>
                <LanguageField />
              </CardContent>
            </Card>
          </div>

          <Card>
            <CardHeader>
              <CardTitle>当前请求与来源</CardTitle>
              <CardDescription>
                在这里给插件请求选来源。程序声音只在本机翻成字幕；已有内容能直接用就直接交付。
                {programsError ? ` 程序列表暂时读不到：${programsError}` : ""}
              </CardDescription>
            </CardHeader>
            <CardContent className="flex flex-col gap-3">
              {rows.length === 0 ? (
                <Empty className="py-10">
                  <EmptyHeader>
                    <EmptyMedia variant="icon">
                      <Inbox />
                    </EmptyMedia>
                    <EmptyTitle>还没有插件提出请求</EmptyTitle>
                    <EmptyDescription>
                      启用插件后，插件发起的发送或接收需求会出现在这里。
                    </EmptyDescription>
                  </EmptyHeader>
                </Empty>
              ) : (
                rows.map((row) => (
                  <RequestCard
                    key={`${row.plugin.manifest.id}/${row.request.port.id}/${row.request.revision}`}
                    programs={programs}
                    row={row}
                  />
                ))
              )}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>宿主提供的内容</CardTitle>
              <CardDescription>
                窗口只向 voxd 要数据；这些计数来自真实工作区状态，不在这里重做处理或翻译。
              </CardDescription>
            </CardHeader>
            <CardContent className="flex flex-wrap gap-2">
              <Badge variant="secondary">插件 {workspace?.plugins.length ?? 0}</Badge>
              <Badge variant="secondary">内容流 {workspace?.streams.length ?? 0}</Badge>
              <Badge variant="secondary">可用处理器 {workspace?.processors?.length ?? 0}</Badge>
              <Badge variant="outline">目标语种 {languageLabel(workspace?.personalLanguage)}</Badge>
            </CardContent>
          </Card>
        </div>
      </div>
    </>
  );
}
