import { useState } from "react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { VendorKey } from "../bindings/github.com/w23x0/Vox/app";
import type { Model } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import type { Names } from "./lang";

// 「模型」设置页：每家厂商一把密钥，下面列出内核报上来的实时翻译模型。
// 厂商和模型都来自内核（driver 报的预设和能力），这里不写死任何一家。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

type Props = {
  keys: VendorKey[];
  models: Model[];
  names: Names;
  onKeys: (k: VendorKey[]) => void;
};

export default function ModelSettings({ keys, models, names, onKeys }: Props) {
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
