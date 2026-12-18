import { useState } from "react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { useTheme, type ThemeMode } from "@/framework/theme";
import { formatTime } from "@/lib/workspace";
import { LanguageField } from "@/components/LanguageField";
import { PageHeader } from "@/components/PageHeader";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Field, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Radio, RadioGroup } from "@/components/ui/radio-group";
import { Switch } from "@/components/ui/switch";

function Row({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div className="flex flex-wrap items-start justify-between gap-2 border-b py-2 last:border-b-0">
      <dt className="text-muted-foreground text-sm">{label}</dt>
      <dd className="min-w-0 break-words text-right text-sm">{value}</dd>
    </div>
  );
}

export function SettingsPage() {
  const { state, workspace, connection, refreshState, connectionMessage } = useAppState();
  const theme = useTheme();
  const [autostartBusy, setAutostartBusy] = useState(false);
  const [autostartError, setAutostartError] = useState("");

  const toggleAutostart = async (enabled: boolean) => {
    if (autostartBusy) return;
    setAutostartBusy(true);
    setAutostartError("");
    try {
      await window.voxHost.call("setAutostart", { enabled });
      await refreshState();
    } catch (err) {
      setAutostartError(errorMessage(err));
    } finally {
      setAutostartBusy(false);
    }
  };

  const themeLabel = theme.mode === "system" ? "跟随系统" : theme.mode === "light" ? "浅色" : "深色";

  return (
    <>
      <PageHeader
        description="第一版设置只放宿主级偏好和只读状态；插件的选项与能力授权在插件管理里，各自独立。"
        title="设置"
      />
      <div className="min-h-0 flex-1 overflow-auto p-6">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-6">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <AlertTitle>voxd 未连接</AlertTitle>
              <AlertDescription>{connectionMessage || "启动 voxd 后窗口会自动重连。"}</AlertDescription>
            </Alert>
          ) : null}

          <div className="grid gap-4 md:grid-cols-2">
            <Card>
              <CardHeader>
                <CardTitle>个人端目标语言</CardTitle>
                <CardDescription>这是个人端唯一的全局偏好，默认不连中继。</CardDescription>
              </CardHeader>
              <CardContent>
                <LanguageField />
              </CardContent>
            </Card>

            <Card>
              <CardHeader>
                <CardTitle>外观</CardTitle>
                <CardDescription>
                  沿用 coss ui 默认组件和变量；当前：{themeLabel}。插件页面会同步这组变量。
                </CardDescription>
              </CardHeader>
              <CardContent>
                <Field>
                  <FieldLabel>窗口主题</FieldLabel>
                  <RadioGroup
                    value={theme.mode}
                    onValueChange={(value) => {
                      if (value === "system" || value === "light" || value === "dark") {
                        theme.setMode(value as ThemeMode);
                      }
                    }}
                  >
                    {(
                      [
                        ["system", "跟随系统"],
                        ["light", "浅色"],
                        ["dark", "深色"],
                      ] as [ThemeMode, string][]
                    ).map(([value, label]) => (
                      <label className="flex cursor-pointer items-center gap-2 text-sm" key={value}>
                        <Radio value={value} />
                        <span>{label}</span>
                      </label>
                    ))}
                  </RadioGroup>
                  <FieldDescription>切换后主题变量实时更新，已打开的插件页面不重载。</FieldDescription>
                </Field>
              </CardContent>
            </Card>
          </div>

          <Card>
            <CardHeader>
              <CardTitle>启动</CardTitle>
              <CardDescription>窗口按需打开、关掉即退出；常驻和插件托管由 voxd 负责，不做托盘。</CardDescription>
            </CardHeader>
            <CardContent className="flex flex-col gap-3">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div>
                  <div className="font-medium text-sm">登录时自动启动 voxd</div>
                  <p className="text-muted-foreground text-xs">
                    只写入 voxd 的自启项；当前状态：{state?.autostart.enabled ? "已开启" : "已关闭"}。
                  </p>
                </div>
                <Switch
                  aria-label="登录时自动启动 voxd"
                  checked={Boolean(state?.autostart.enabled)}
                  disabled={!state || autostartBusy}
                  onCheckedChange={(checked) => void toggleAutostart(Boolean(checked))}
                />
              </div>
              {state?.autostart.error ? (
                <Alert variant="warning">
                  <AlertTitle>自启项读取失败</AlertTitle>
                  <AlertDescription>{state.autostart.error}</AlertDescription>
                </Alert>
              ) : null}
              {autostartError ? (
                <Alert variant="error">
                  <AlertTitle>没有改成功</AlertTitle>
                  <AlertDescription>{autostartError}</AlertDescription>
                </Alert>
              ) : null}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>宿主状态</CardTitle>
              <CardDescription>窗口只向 voxd 要数据；这里显示它报告的当前状态。</CardDescription>
            </CardHeader>
            <CardContent>
              <dl className="divide-y">
                <Row
                  label="voxd 连接"
                  value={
                    <Badge
                      variant={
                        connection === "connected"
                          ? "success"
                          : connection === "disconnected"
                            ? "error"
                            : "outline"
                      }
                    >
                      {connection === "connected"
                        ? "已连接"
                        : connection === "disconnected"
                          ? "未连接"
                          : "连接中"}
                    </Badge>
                  }
                />
                <Row label="宿主" value={state?.shell || "未读取"} />
                <Row label="进程编号" value={state ? String(state.pid) : "—"} />
                <Row label="启动时间" value={state ? formatTime(state.started) : "—"} />
                <Row
                  label="插件 / 内容流"
                  value={`${workspace?.plugins.length ?? 0} / ${workspace?.streams.length ?? 0}`}
                />
                <Row
                  label="剪贴板工具"
                  value={
                    state?.output.clipboard.length
                      ? state.output.clipboard.join("、")
                      : "未找到"
                  }
                />
                <Row
                  label="粘贴工具"
                  value={state?.output.paste.length ? state.output.paste.join("、") : "未找到"}
                />
                <Row label="会话类型" value={state?.output.session || "—"} />
              </dl>
              {state?.output.hint ? (
                <Alert className="mt-4" variant="warning">
                  <AlertDescription>{state.output.hint}</AlertDescription>
                </Alert>
              ) : null}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>快捷键</CardTitle>
              <CardDescription>焦点在插件页面里时也会转给 Vox 窗口；页面自己调用 preventDefault 时可以保留按键。</CardDescription>
            </CardHeader>
            <CardContent className="flex flex-wrap gap-2">
              <Badge variant="outline">Ctrl / Cmd K · 跳转页面</Badge>
              <Badge variant="outline">Ctrl / Cmd , · 设置</Badge>
            </CardContent>
          </Card>
        </div>
      </div>
    </>
  );
}
