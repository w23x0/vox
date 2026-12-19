import { useState } from "react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { useTheme, type ThemeMode } from "@/framework/theme";
import { LanguageSelect } from "@/components/LanguageSelect";
import { PageHeader } from "@/components/PageHeader";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";

const THEMES: Record<ThemeMode, string> = {
  system: "跟随系统",
  light: "浅色",
  dark: "深色",
};

export function SettingsPage() {
  const { state, connection, connectionMessage, refreshState } = useAppState();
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

  const connectionBadge =
    connection === "connected"
      ? { label: "已连接", variant: "success" as const }
      : connection === "disconnected"
        ? { label: "未运行", variant: "error" as const }
        : { label: "连接中", variant: "outline" as const };

  return (
    <>
      <PageHeader title="设置" />
      <div className="min-h-0 flex-1 overflow-auto px-5 py-4">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-4">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <AlertDescription>
                {connectionMessage || "Vox 后台没有运行，启动后窗口会自动重新连接。"}
              </AlertDescription>
            </Alert>
          ) : null}

          <Card>
            <CardContent className="grid gap-4 p-4 md:grid-cols-2">
              <div className="flex flex-col gap-2">
                <span className="font-medium text-sm">目标语言</span>
                <LanguageSelect id="settings-language" />
              </div>
              <div className="flex flex-col gap-2 md:border-l md:pl-4">
                <span className="font-medium text-sm">外观</span>
                <Select
                  items={THEMES}
                  onValueChange={(value) => {
                    if (value === "system" || value === "light" || value === "dark") theme.setMode(value);
                  }}
                  value={theme.mode}
                >
                  <SelectTrigger aria-label="外观" className="w-48">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {Object.entries(THEMES).map(([value, label]) => (
                      <SelectItem key={value} value={value}>
                        {label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </CardContent>
          </Card>

          <Card>
            <CardContent className="flex flex-wrap items-center justify-between gap-3 p-4">
              <div>
                <div className="font-medium text-sm">登录时自动启动</div>
                <p className="text-muted-foreground text-xs">
                  {state?.autostart.enabled ? "已开启" : "已关闭"}
                </p>
              </div>
              <Switch
                aria-label="登录时自动启动"
                checked={Boolean(state?.autostart.enabled)}
                disabled={!state || autostartBusy}
                onCheckedChange={(checked) => void toggleAutostart(Boolean(checked))}
              />
            </CardContent>
          </Card>

          {state?.autostart.error || autostartError ? (
            <Alert variant="warning">
              <AlertDescription>{state?.autostart.error || autostartError}</AlertDescription>
            </Alert>
          ) : null}

          <Card>
            <CardContent className="flex flex-col gap-2.5 p-4 text-sm">
              <div className="flex items-center justify-between gap-3">
                <span className="text-muted-foreground">后台</span>
                <Badge size="sm" variant={connectionBadge.variant}>
                  {connectionBadge.label}
                </Badge>
              </div>
              <div className="flex items-center justify-between gap-3">
                <span className="text-muted-foreground">剪贴板</span>
                <span className="text-right text-xs">
                  {state?.output.clipboard.length ? state.output.clipboard.join("、") : "不可用"}
                </span>
              </div>
              <div className="flex items-center justify-between gap-3">
                <span className="text-muted-foreground">粘贴</span>
                <span className="text-right text-xs">
                  {state?.output.paste.length ? state.output.paste.join("、") : "不可用"}
                </span>
              </div>
              {state?.output.hint ? (
                <p className="text-muted-foreground text-xs">{state.output.hint}</p>
              ) : null}
            </CardContent>
          </Card>
        </div>
      </div>
    </>
  );
}
