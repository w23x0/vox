import { useEffect, useState } from "react";
import { Copy, RefreshCw, Trash2 } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { APIStatus } from "../bindings/github.com/w23x0/Vox/app";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";

// 「接口」设置页：
// - 本机接口：App 把内核接口开在本机，外部程序（Discord 插件、dictate 等）凭本机令牌来用 App 里的模型。
// - 别的电脑：节点入口，单独的端口、默认关，只放行名单里的机器，对方还要出示本机签给它的凭证。
// 令牌和凭证都不经过前端：「复制」由 Go 直接写进剪贴板。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function ApiSettings() {
  const [st, setSt] = useState<APIStatus | null>(null);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);
  const [id, setId] = useState("");
  const [name, setName] = useState("");
  const [copiedId, setCopiedId] = useState("");
  const [port, setPort] = useState("");

  useEffect(() => {
    VoxService.APIStatus().then(setSt);
    // 「正在用」的会话数会变，开着这页时隔几秒刷新一次。
    const t = setInterval(() => VoxService.APIStatus().then(setSt), 3000);
    return () => clearInterval(t);
  }, []);

  const run = (p: Promise<APIStatus>, after?: () => void) => {
    setError("");
    p.then((s) => {
      setSt(s);
      after?.();
    }).catch((e) => {
      setError(errMsg(e));
      VoxService.APIStatus().then(setSt);
    });
  };
  const copy = () => {
    setError("");
    VoxService.CopyAPIToken()
      .then(() => {
        setCopied(true);
        setTimeout(() => setCopied(false), 1500);
      })
      .catch((e) => setError(errMsg(e)));
  };
  const add = () =>
    run(VoxService.AddAllowedMachine(id, name), () => {
      setId("");
      setName("");
    });
  const copyToken = (mid: string) => {
    setError("");
    VoxService.CopyMachineToken(mid)
      .then(() => {
        setCopiedId(mid);
        setTimeout(() => setCopiedId(""), 1500);
      })
      .catch((e) => setError(errMsg(e)));
  };
  const savePort = () => {
    const n = Number(port);
    if (!port || n === st?.node.port) return setPort("");
    run(VoxService.SetNodePort(n), () => setPort(""));
  };

  const node = st?.node;
  const machines = node?.machines ?? [];
  const state = !st ? "" : !st.enabled ? "已关闭" : st.listening ? "已打开" : "没能打开";
  const nodeState = !node ? "" : !node.open ? "已关闭" : node.listening ? "已打开" : "没能打开";

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>本机接口</CardTitle>
          <CardDescription>
            让本机的其他程序（比如 Discord 插件、语音输入工具）用这里配好的模型，不用各自再填一遍密钥。只听本机地址，别的电脑连不进来。
          </CardDescription>
          <CardAction>
            <div className="flex items-center gap-2">
              <Label htmlFor="api-on" className="text-sm font-normal">
                打开
              </Label>
              <Switch id="api-on" checked={!!st?.enabled} disabled={!st} onCheckedChange={(v) => run(VoxService.SetAPIEnabled(v))} />
            </div>
          </CardAction>
        </CardHeader>
        <CardContent className="flex flex-col gap-2 text-sm">
          <Row label="状态">
            <span className={st?.enabled && !st.listening ? "text-destructive" : ""}>{state}</span>
          </Row>
          {st?.error && <div className="text-destructive">{st.error}</div>}
          <Row label="地址">
            <code className="rounded bg-muted px-1.5 py-0.5 text-xs">{st?.addr}</code>
          </Row>
          <Row label="令牌">
            <Button size="sm" variant="outline" onClick={copy}>
              <Copy />
              {copied ? "已复制" : "复制令牌"}
            </Button>
            {st?.tokenFile && <span className="text-xs text-muted-foreground">也存在 {st.tokenFile}</span>}
          </Row>
          <div className="text-xs text-muted-foreground">
            调用时带上请求头 <code>Authorization: Bearer &lt;令牌&gt;</code>。模型名用「模型」页里的名字，例如 dashscope/livetranslate。
          </div>
          {error && <div className="text-destructive">{error}</div>}
        </CardContent>
      </Card>

      <Card size="sm">
        <CardHeader>
          <CardTitle>让别的电脑借用</CardTitle>
          <CardDescription>
            打开后，名单里的电脑可以连进来用你这里的模型，用的是你的密钥和额度，内容会经过你这台电脑。名单之外的电脑连不进来；移出名单会立即断开它。
          </CardDescription>
          <CardAction>
            <div className="flex items-center gap-2">
              <Label htmlFor="node-on" className="text-sm font-normal">
                打开
              </Label>
              <Switch
                id="node-on"
                checked={!!node?.open}
                disabled={!node?.available}
                onCheckedChange={(v) => run(VoxService.SetNodeOpen(v))}
              />
            </div>
          </CardAction>
        </CardHeader>
        <CardContent className="flex flex-col gap-3 text-sm">
          <Row label="状态">
            <span className={node?.open && !node.listening ? "text-destructive" : ""}>{nodeState}</span>
          </Row>
          {node?.error && <div className="text-destructive">{node.error}</div>}
          <Row label="端口">
            <Input
              className="h-8 w-24"
              inputMode="numeric"
              placeholder={String(node?.port ?? "")}
              value={port}
              onChange={(e) => setPort(e.target.value.replace(/\D/g, ""))}
              onBlur={savePort}
              onKeyDown={(e) => e.key === "Enter" && savePort()}
            />
          </Row>
          {node?.listening && (
            <div className="flex flex-col gap-1">
              <span className="text-muted-foreground">对方连这些地址之一（同一局域网可直接连；不在一个网络要在路由器上转发这个端口）：</span>
              {(node.urls ?? []).length === 0 ? (
                <span className="text-muted-foreground">（没找到本机的网络地址）</span>
              ) : (
                (node.urls ?? []).map((u) => (
                  <code key={u} className="w-fit rounded bg-muted px-1.5 py-0.5 text-xs">
                    {u}
                  </code>
                ))
              )}
            </div>
          )}
          <Row label="本机身份">
            <code className="min-w-0 truncate rounded bg-muted px-1.5 py-0.5 text-xs" title={st?.machineId}>
              {st?.machineId || "（读取失败）"}
            </code>
          </Row>
          {machines.length === 0 ? (
            <div className="text-muted-foreground">名单是空的。</div>
          ) : (
            <div className="flex flex-col gap-1">
              {machines.map((m) => (
                <div key={m.id} className="flex items-center gap-2">
                  <span className="w-28 truncate font-medium" title={m.id}>
                    {m.name}
                  </span>
                  <span className={m.expired ? "flex-1 text-xs text-destructive" : "flex-1 text-xs text-muted-foreground"}>
                    {m.active > 0 ? `正在用（${m.active}）· ` : ""}
                    {!m.hasToken ? "还没有凭证" : m.expired ? "凭证已过期" : `凭证到 ${new Date(m.expires).toLocaleDateString()}`}
                  </span>
                  <label
                    className="flex items-center gap-1.5 text-xs text-muted-foreground"
                    title={
                      m.deliver && !m.tokenDeliver
                        ? "签给它的是旧凭证，不带送字权限：点右边的「重新签发」，把新凭证再发给对方"
                        : "开着时它说的话可以推到本机显示（「听懂别人」和悬浮字幕里）"
                    }
                  >
                    <Switch size="sm" checked={m.deliver} onCheckedChange={(v) => run(VoxService.SetMachineDeliver(m.id, v))} />
                    <span className={m.deliver && !m.tokenDeliver ? "text-destructive" : ""}>可以给我送字</span>
                  </label>
                  <Button size="sm" variant="outline" disabled={!m.hasToken} onClick={() => copyToken(m.id)}>
                    <Copy />
                    {copiedId === m.id ? "已复制" : "复制凭证"}
                  </Button>
                  <Button size="icon" variant="ghost" title="重新签发凭证（旧的作废）" onClick={() => run(VoxService.RenewMachineToken(m.id))}>
                    <RefreshCw />
                  </Button>
                  <Button size="icon" variant="ghost" title="移出名单（立即断开）" onClick={() => run(VoxService.RemoveAllowedMachine(m.id))}>
                    <Trash2 />
                  </Button>
                </div>
              ))}
            </div>
          )}
          <div className="flex flex-wrap items-center gap-2">
            <Input className="h-8 w-32" placeholder="名字" value={name} onChange={(e) => setName(e.target.value)} />
            <Input
              className="h-8 min-w-0 flex-1"
              placeholder="对方「接口」页上的本机身份"
              value={id}
              onChange={(e) => setId(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && id && add()}
            />
            <Button size="sm" onClick={add} disabled={!id || !node?.available}>
              加入
            </Button>
          </div>
          <div className="text-xs text-muted-foreground">
            加入后点「复制凭证」发给对方。凭证只有那台电脑能用，别人拿到也用不了。打开「可以给我送字」后，对方说的话会推到本机显示，随时可以关。地址是明文连接，跨网络时内容可能被中间人看到。
          </div>
        </CardContent>
      </Card>
    </div>
  );
}

function Row({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex items-center gap-2">
      <span className="w-16 shrink-0 text-muted-foreground">{label}</span>
      {children}
    </div>
  );
}
