import type { HotkeyStatus } from "../bindings/github.com/w23x0/Vox/app/models";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";

// 全局热键设置页。按键组合由桌面保管（Wayland 下程序不能自己抓全局按键）：
// 启用时桌面弹出对话框让用户给每个动作选键，App 这里只显示桌面告诉我们的绑定。

type Props = {
  status: HotkeyStatus | null;
  busy: boolean; // 正在等桌面的对话框
  error: string;
  enable: () => void;
  disable: () => void;
  configure: () => void;
};

export default function HotkeySettings({ status, busy, error, enable, disable, configure }: Props) {
  if (!status) return <div className="p-4 text-sm text-muted-foreground">正在检查桌面是否支持全局热键…</div>;
  if (!status.supported)
    return (
      <Card size="sm">
        <CardHeader>
          <CardTitle>全局热键</CardTitle>
          <CardDescription>{status.reason || "当前桌面不支持全局热键"}</CardDescription>
        </CardHeader>
        <CardContent className="text-xs text-muted-foreground">
          全局热键依赖桌面的 xdg-desktop-portal 全局快捷键接口（KDE Plasma 6、GNOME 48 及以上等提供）。
        </CardContent>
      </Card>
    );

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>全局热键</CardTitle>
          <CardDescription>
            在游戏、视频全屏时也能用键盘控制 Vox。按键由桌面管理：启用时桌面会弹出对话框，请在里面为每个动作选择按键；以后启动会自动沿用。
          </CardDescription>
          <CardAction>
            {status.enabled ? (
              <Button size="sm" variant="outline" onClick={disable} disabled={busy}>
                停用
              </Button>
            ) : (
              <Button size="sm" onClick={enable} disabled={busy}>
                {busy ? "请在桌面对话框里设置…" : "启用全局热键"}
              </Button>
            )}
          </CardAction>
        </CardHeader>
        {error && <CardContent className="text-sm break-words text-destructive">{error}</CardContent>}
      </Card>
      <Card size="sm">
        <CardHeader>
          <CardTitle className="text-sm">动作与按键</CardTitle>
          <CardDescription>
            {status.canConfigure ? "要改按键，点「更改按键」，桌面会弹出设置对话框。" : "当前桌面不支持在 App 里改键，请到系统设置的「快捷键」里找到 Vox 修改。"}
          </CardDescription>
          {status.enabled && status.canConfigure && (
            <CardAction>
              <Button size="sm" variant="outline" onClick={configure}>
                更改按键
              </Button>
            </CardAction>
          )}
        </CardHeader>
        <CardContent className="flex flex-col divide-y">
          {(status.shortcuts ?? []).map((s) => (
            <div key={s.id} className="flex items-center justify-between gap-3 py-2 text-sm">
              <span>{s.description}</span>
              {!status.enabled ? (
                <span className="text-xs text-muted-foreground">未启用</span>
              ) : s.trigger ? (
                <Badge variant="secondary" className="font-mono">
                  {s.trigger}
                </Badge>
              ) : (
                <span className="text-xs text-muted-foreground">未设置按键</span>
              )}
            </div>
          ))}
        </CardContent>
      </Card>
    </div>
  );
}
