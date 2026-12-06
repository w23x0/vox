import { useEffect, useState } from "react";
import { RefreshCw, Trash2 } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { BorrowStatus, VendorKey } from "../bindings/github.com/w23x0/Vox/app";
import type { Model } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import type { Names } from "./lang";

// 「模型」设置页：每家厂商一把密钥；借别的电脑的模型；下面列出内核报上来的实时翻译模型。
// 厂商和模型都来自内核（driver 报的预设和能力），这里不写死任何一家；借来的模型在哪台电脑上调也由内核选。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

type Props = {
  keys: VendorKey[];
  models: Model[];
  names: Names;
  onKeys: (k: VendorKey[]) => void;
  onModels: () => void; // 借来的电脑变了，可用的模型跟着变
};

export default function ModelSettings({ keys, models, names, onKeys, onModels }: Props) {
  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>厂商密钥</CardTitle>
          <CardDescription>填了哪家的密钥，就能用哪家的模型。密钥存在系统钥匙串里，只在本机使用。</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {keys.map((k) => (
            <KeyRow key={k.id} vendor={k} onKeys={onKeys} />
          ))}
        </CardContent>
      </Card>
      <BorrowCard onModels={onModels} />
      <Card size="sm">
        <CardHeader>
          <CardTitle>实时翻译模型</CardTitle>
          <CardDescription>翻译页里选「自动选择」时，按下面的顺序挑第一个支持所选语种的模型。</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {models.map((m) => (
            <ModelRow key={m.name} model={m} names={names} />
          ))}
        </CardContent>
      </Card>
    </div>
  );
}

// 借别的电脑的模型：填对方的地址和对方签给本机的凭证。App 只录入和展示，用哪台电脑由内核按延迟选。
function BorrowCard({ onModels }: { onModels: () => void }) {
  const [st, setSt] = useState<BorrowStatus | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState("");
  const [name, setName] = useState("");
  const [addr, setAddr] = useState("");
  const [token, setToken] = useState("");
  const [mine, setMine] = useState(false);

  useEffect(() => {
    VoxService.Borrowed().then(setSt);
    // 「正在用」会变，开着这页时隔几秒刷新一次。
    const t = setInterval(() => VoxService.Borrowed().then(setSt), 3000);
    return () => clearInterval(t);
  }, []);

  const run = (what: string, p: Promise<BorrowStatus>, after?: () => void) => {
    setError("");
    setBusy(what);
    p.then((s) => {
      setSt(s);
      onModels();
      after?.();
    })
      .catch((e) => {
        setError(errMsg(e));
        VoxService.Borrowed().then(setSt);
      })
      .finally(() => setBusy(""));
  };
  const add = () =>
    run("add", VoxService.AddBorrowed({ name, addr, token, mine }), () => {
      setName("");
      setAddr("");
      setToken("");
      setMine(false);
    });

  const machines = st?.machines ?? [];
  return (
    <Card size="sm">
      <CardHeader>
        <CardTitle>借别的电脑的模型</CardTitle>
        <CardDescription>
          朋友（或你自己的另一台电脑）在它的「接口」页把你的本机身份加进名单、复制凭证发给你，填到这里就能用它那边的模型。同一个模型本机和别的电脑都有时，每次自动挑快的那台，翻译页会显示是谁在调。经别人的电脑调，内容会经过对方。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-3 text-sm">
        {st?.error && <div className="text-destructive">{st.error}</div>}
        {machines.length === 0 ? (
          <div className="text-muted-foreground">还没有借别的电脑。</div>
        ) : (
          <div className="flex flex-col gap-2">
            {machines.map((m) => (
              <div key={m.id} className="flex flex-col gap-0.5">
                <div className="flex items-center gap-2">
                  <span className="w-28 truncate font-medium" title={`${m.id}\n${m.url}`}>
                    {m.name}
                  </span>
                  <span className={m.expired ? "flex-1 text-xs text-destructive" : "flex-1 text-xs text-muted-foreground"}>
                    {m.active > 0 ? `正在用（${m.active}）· ` : ""}
                    {(m.models ?? []).length} 个模型
                    {m.expired ? " · 凭证已过期，请对方重新签发" : m.expires ? ` · 凭证到 ${new Date(m.expires).toLocaleDateString()}` : ""}
                  </span>
                  <Label className="text-xs font-normal text-muted-foreground" htmlFor={`mine-${m.id}`}>
                    自己的电脑
                  </Label>
                  <Switch
                    id={`mine-${m.id}`}
                    checked={m.mine}
                    disabled={!!busy}
                    onCheckedChange={(v) => run("mine", VoxService.SetBorrowedMine(m.id, v))}
                  />
                  <Button
                    size="icon"
                    variant="ghost"
                    title="重新问对方有哪些模型"
                    disabled={!!busy}
                    onClick={() => run("refresh", VoxService.RefreshBorrowed(m.id))}
                  >
                    <RefreshCw className={busy === "refresh" ? "animate-spin" : ""} />
                  </Button>
                  <Button
                    size="icon"
                    variant="ghost"
                    title="不再借这台电脑"
                    disabled={!!busy}
                    onClick={() => run("remove", VoxService.RemoveBorrowed(m.id))}
                  >
                    <Trash2 />
                  </Button>
                </div>
                <div className="truncate pl-28 text-xs text-muted-foreground" title={(m.models ?? []).join("\n")}>
                  {(m.models ?? []).join("、")}
                </div>
              </div>
            ))}
          </div>
        )}
        <div className="flex flex-col gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <Input className="h-8 w-32" placeholder="名字" value={name} onChange={(e) => setName(e.target.value)} />
            <Input
              className="h-8 min-w-0 flex-1"
              placeholder="对方「接口」页列出的地址，如 192.168.1.20:8787"
              value={addr}
              onChange={(e) => setAddr(e.target.value)}
            />
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <Input
              type="password"
              autoComplete="off"
              className="h-8 min-w-0 flex-1"
              placeholder="对方复制给你的凭证（vt1. 开头）"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              onKeyDown={(e) => e.key === "Enter" && name && addr && token && add()}
            />
            <Label className="text-sm font-normal" htmlFor="borrow-mine">
              自己的电脑
            </Label>
            <Switch id="borrow-mine" checked={mine} onCheckedChange={setMine} />
            <Button size="sm" onClick={add} disabled={!name || !addr || !token || !!busy}>
              {busy === "add" ? "连接中…" : "添加"}
            </Button>
          </div>
        </div>
        {error && <div className="text-destructive">{error}</div>}
      </CardContent>
    </Card>
  );
}

function KeyRow({ vendor, onKeys }: { vendor: VendorKey; onKeys: (k: VendorKey[]) => void }) {
  const [editing, setEditing] = useState(false);
  const [value, setValue] = useState("");
  const [error, setError] = useState("");
  const done = (p: PromiseLike<VendorKey[] | null>) =>
    Promise.resolve(p)
      .then((k) => {
        onKeys(k ?? []);
        setValue("");
        setEditing(false);
        setError("");
      })
      .catch((e) => setError(errMsg(e)));
  const label = !vendor.set ? "未填写" : vendor.source === "keyring" ? "已保存在系统钥匙串" : "来自环境变量（开发用）";
  return (
    <div className="flex flex-col gap-1">
      <div className="flex flex-wrap items-center gap-2 text-sm">
        <span className="w-28 font-medium">{vendor.name}</span>
        <span className={vendor.set ? "text-muted-foreground" : "text-muted-foreground/70"}>{label}</span>
        <div className="ml-auto flex items-center gap-2">
          {editing ? (
            <>
              <Input
                type="password"
                placeholder="粘贴 API Key"
                value={value}
                autoComplete="off"
                autoFocus
                className="h-8 w-56"
                onChange={(e) => setValue(e.target.value)}
                onKeyDown={(e) => e.key === "Enter" && value && done(VoxService.SaveKey(vendor.id, value))}
              />
              <Button size="sm" onClick={() => done(VoxService.SaveKey(vendor.id, value))} disabled={!value}>
                保存
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setEditing(false)}>
                取消
              </Button>
            </>
          ) : (
            <>
              <Button size="sm" variant="outline" onClick={() => setEditing(true)}>
                {vendor.set ? "更换" : "填写"}
              </Button>
              {vendor.source === "keyring" && (
                <Button size="sm" variant="ghost" onClick={() => done(VoxService.DeleteKey(vendor.id))}>
                  删除
                </Button>
              )}
            </>
          )}
        </div>
      </div>
      {error && <div className="text-sm text-destructive">{error}</div>}
    </div>
  );
}

// 语种能力用一句话说清：源语种能不能指定、目标语种有没有官方列表。
function describe(m: Model, names: Names): string {
  const t = m.translate;
  if (!t) return "";
  const src = t.any_source
    ? "源语种可自动识别也可指定任意语种"
    : t.sources?.length
      ? `源语种可自动识别，也可指定 ${t.sources.length} 种`
      : t.auto_source
        ? "源语种只能自动识别"
        : "源语种必须指定";
  const dst = t.targets?.length
    ? `可译成 ${t.targets.length} 种语言（${t.targets.slice(0, 6).map(names).join("、")}${t.targets.length > 6 ? "…" : ""}）`
    : "没有公布支持的目标语种列表，常用语种都可以试";
  return `${src}；${dst}`;
}

function ModelRow({ model, names }: { model: Model; names: Names }) {
  return (
    <div className="flex flex-col gap-0.5 text-sm">
      <div className="flex items-center gap-2">
        <span className="font-medium">{model.title}</span>
        <span className="text-xs text-muted-foreground">{model.vendorName}</span>
        <Badge variant={model.unavailable ? "outline" : "secondary"} className="ml-auto">
          {model.unavailable ? "不可用" : "可用"}
        </Badge>
      </div>
      <div className="text-xs text-muted-foreground">{model.unavailable || describe(model, names)}</div>
    </div>
  );
}

// 卡片顶部的小结，给翻译页的提示用。
export function keysSummary(keys: VendorKey[]): string {
  const set = keys.filter((k) => k.set);
  return set.length === 0 ? "还没有填写任何厂商的密钥" : `已填密钥：${set.map((k) => k.name).join("、")}`;
}
