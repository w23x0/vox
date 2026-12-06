import { useEffect, useState } from "react";
import { Copy, Trash2 } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { ListenersStatus } from "../bindings/github.com/w23x0/Vox/app";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";

// 「听的人」页：说话时把字直接送给别的电脑上的人看（不经过本机，由借来的中继送）。
// 主人按对方的机器身份加人，「复制邀请」由 Go 直接写剪贴板（里面有只给对方用的凭证，不经过前端），
// 对方运行 vox listen -invite <邀请> 看字。说话面板打开「送给听的人」后生效；用哪台中继由内核按延迟选，
// 选中的那台和三段延迟显示在说话面板上。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function ListenerSettings() {
  const [st, setSt] = useState<ListenersStatus | null>(null);
  const [error, setError] = useState("");
  const [id, setId] = useState("");
  const [name, setName] = useState("");
  const [copied, setCopied] = useState("");

  useEffect(() => {
    VoxService.Listeners().then(setSt);
  }, []);

  const run = (p: Promise<ListenersStatus>, after?: () => void) => {
    setError("");
    p.then((s) => {
      setSt(s);
      after?.();
    }).catch((e) => {
      setError(errMsg(e));
      VoxService.Listeners().then(setSt);
    });
  };
  const add = () =>
    run(VoxService.AddListener(id, name), () => {
      setId("");
      setName("");
    });
  const copy = (machine: string) => {
    setError("");
    VoxService.CopyListenerInvite(machine)
      .then(() => {
        setCopied(machine);
        setTimeout(() => setCopied(""), 1500);
      })
      .catch((e) => setError(errMsg(e)));
  };

  const listeners = st?.listeners ?? [];

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>听的人</CardTitle>
          <CardDescription>
            说话时把字幕直接送给名单里的人看。字由借来的、开着中继的电脑调模型后直接送过去，不绕回本机；用哪台由延迟决定。
            {st?.sealed ? "字幕是加密的，只有那台中继和名单里的人看得到。" : ""}
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3 text-sm">
          {st?.error && <div className="text-destructive">{st.error}</div>}
          {listeners.length === 0 ? (
            <div className="text-muted-foreground">名单是空的。</div>
          ) : (
            <div className="flex flex-col gap-1">
              {listeners.map((l) => (
                <div key={l.machine} className="flex items-center gap-2">
                  <span className="w-28 truncate font-medium" title={l.machine}>
                    {l.name || `机器 ${l.machine.slice(0, 8)}…`}
                  </span>
                  <span className="flex-1 text-xs text-muted-foreground">邀请到 {new Date(l.not_after).toLocaleDateString()} 有效</span>
                  <Button size="sm" variant="outline" onClick={() => copy(l.machine)}>
                    <Copy />
                    {copied === l.machine ? "已复制" : "复制邀请"}
                  </Button>
                  <Button size="icon" variant="ghost" title="移出名单（立即断开，之后的字他看不到）" onClick={() => run(VoxService.RemoveListener(l.machine))}>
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
              placeholder="对方的本机身份（vox id 或 App「接口」页）"
              value={id}
              onChange={(e) => setId(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && id && add()}
            />
            <Button size="sm" onClick={add} disabled={!id || !!st?.error}>
              加入
            </Button>
          </div>
          {error && <div className="text-destructive">{error}</div>}
          <div className="text-xs text-muted-foreground">
            加入后点「复制邀请」发给对方，对方运行 <code>vox listen -invite &lt;邀请&gt;</code> 就能看字。邀请里带着现在借来的中继，以后借了新的中继要重新复制一次。
            中继要对方用 <code>vox -node -relay</code> 开着，再在「模型」页借过来。
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
