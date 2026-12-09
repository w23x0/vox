import { useEffect, useState } from "react";
import { Copy } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { APIStatus } from "../bindings/github.com/w23x0/Vox/app";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";

// 「接口」设置页：
// - 本机接口：App 把内核接口开在本机，外部程序（Discord 插件、dictate 等）凭本机令牌来用 App 里的模型。
// 令牌不经过前端：「复制」由 Go 直接写进剪贴板。
// 别的电脑连本机（熟人配对）在「插件」页的配对插件里管。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function ApiSettings() {
  const [st, setSt] = useState<APIStatus | null>(null);
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    VoxService.APIStatus().then(setSt);
  }, []);

  const run = (p: Promise<APIStatus>) => {
    setError("");
    p.then(setSt).catch((e) => {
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
  const state = !st ? "" : !st.enabled ? "已关闭" : st.listening ? "已打开" : "没能打开";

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
            调用时带上请求头 <code>Authorization: Bearer &lt;令牌&gt;</code>。模型名用「模型」页里每个模型后面的灰色名字（渠道 ID/模型名），例如 dashscope/qwen-flash；本机接口只列能做文本的模型。
          </div>
          {error && <div className="text-destructive">{error}</div>}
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
