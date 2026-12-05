import { useEffect, useState } from "react";
import type { Config as VRChatConfig } from "../bindings/github.com/w23x0/Vox/app/vrchat/models";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { cn } from "@/lib/utils";

// VRChat 聊天框设置页：开关、发哪几路、OSC 地址和端口。
// 发送节奏（两条之间至少 2 秒、超长按 144 字切分）在 Go 里固定，不给用户调。

type Props = {
  cfg: VRChatConfig | null;
  error: string;
  change: (c: VRChatConfig) => void;
};

export default function VRChatSettings({ cfg, error, change }: Props) {
  // 地址和端口先在本地编辑，失焦或回车时才提交：避免每敲一个字就按半截地址重建一次输出。
  const [host, setHost] = useState("");
  const [port, setPort] = useState("");
  useEffect(() => {
    if (cfg) {
      setHost(cfg.host);
      setPort(String(cfg.port));
    }
  }, [cfg?.host, cfg?.port]);

  const commitAddr = () => {
    if (!cfg) return;
    const p = Number(port);
    if (host.trim() === cfg.host && p === cfg.port) return;
    change({ ...cfg, host: host.trim(), port: Number.isInteger(p) ? p : cfg.port });
  };
  const onEnter = (e: React.KeyboardEvent) => e.key === "Enter" && commitAddr();

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>VRChat 聊天框</CardTitle>
          <CardDescription>
            把译文经 OSC 显示在你头顶的聊天框里，让别人看懂你说的话。需要先在 VRChat 的快捷菜单里打开 OSC（Options → OSC → Enabled）。
          </CardDescription>
          <CardAction>
            <Toggle label="发送" checked={!!cfg?.enabled} disabled={!cfg} onChange={(v) => cfg && change({ ...cfg, enabled: v })} />
          </CardAction>
        </CardHeader>
        {error && <CardContent className="text-sm text-destructive">{error}</CardContent>}
      </Card>
      <Card size="sm">
        <CardHeader>
          <CardTitle className="text-sm">发送内容</CardTitle>
          <CardDescription>只发说完的整句译文；说话时聊天框显示「正在输入」。句子来得快时会合并，两条之间至少隔 2 秒，超过 144 字自动分条。</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-2">
          <Toggle label="「说出去」的译文（我说的话）" checked={!!cfg?.speak} disabled={!cfg} onChange={(v) => cfg && change({ ...cfg, speak: v })} />
          <Toggle
            label="「听进来」的译文（别人说的话，一般不需要）"
            checked={!!cfg?.listen}
            disabled={!cfg}
            onChange={(v) => cfg && change({ ...cfg, listen: v })}
          />
        </CardContent>
      </Card>
      <Card size="sm">
        <CardHeader>
          <CardTitle className="text-sm">OSC 地址</CardTitle>
          <CardDescription>VRChat 默认在本机 9000 端口接收；VRChat 跑在别的机器上或改过端口时才需要改。</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-wrap items-center gap-2">
          <Input className="h-8 w-44" value={host} disabled={!cfg} placeholder="127.0.0.1" onChange={(e) => setHost(e.target.value)} onBlur={commitAddr} onKeyDown={onEnter} />
          <span className="text-sm text-muted-foreground">:</span>
          <Input
            className="h-8 w-24"
            type="number"
            min={1}
            max={65535}
            value={port}
            disabled={!cfg}
            placeholder="9000"
            onChange={(e) => setPort(e.target.value)}
            onBlur={commitAddr}
            onKeyDown={onEnter}
          />
        </CardContent>
      </Card>
    </div>
  );
}

function Toggle({ label, checked, disabled, onChange }: { label: string; checked: boolean; disabled?: boolean; onChange: (v: boolean) => void }) {
  return (
    <Label className={cn("gap-2 text-sm font-normal", disabled && "opacity-50")}>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} />
      {label}
    </Label>
  );
}
