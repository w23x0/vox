import { useEffect, useState } from "react";
import { Plus, RefreshCw, Trash2, X } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { BorrowStatus, ChannelView, ChannelsView } from "../bindings/github.com/w23x0/Vox/app";
import type { Channel, Model as ChannelModel, Protocol } from "../bindings/github.com/w23x0/Vox/app/channel/models";
import type { Spec } from "../bindings/github.com/w23x0/Vox/contract/models";
import type { Model } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import { Choice } from "@/components/choice";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Separator } from "@/components/ui/separator";
import { modelLabel, type Names } from "./lang";

// 「模型」设置页：渠道（协议 + 地址 + 密钥）→ 模型；借别的电脑的模型；下面列出能做实时翻译的模型。
// 协议、内置渠道模板和模型能做什么都来自内核（driver 声明的），这里不写死任何一家；借来的模型在哪台电脑上调也由内核选。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

type Props = {
  models: Model[];
  names: Names;
  onModels: () => void; // 渠道、密钥或借来的电脑变了，可用的模型跟着变
};

export default function ModelSettings({ models, names, onModels }: Props) {
  const [view, setView] = useState<ChannelsView | null>(null);
  useEffect(() => {
    VoxService.Channels().then(setView);
  }, []);
  const onView = (v: ChannelsView) => {
    setView(v);
    onModels();
  };
  const protocols = view?.protocols ?? [];
  const channels = view?.channels ?? [];
  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>渠道</CardTitle>
          <CardDescription>
            一个渠道 = 一种协议 + 地址 + 密钥，下面挂若干模型；同一种协议可以配多个渠道（不同地址、不同账号）。密钥存在系统钥匙串里，只在本机使用。模型能做什么以填好后实际打开的结果为准。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3 text-sm">
          {view?.error && <div className="text-destructive">渠道设置读不出来，暂时不能修改：{view.error}</div>}
          {view && channels.length === 0 && <div className="text-muted-foreground">还没有渠道。</div>}
          {channels.map((c, i) => (
            <div key={c.id} className="flex flex-col gap-3">
              {i > 0 && <Separator />}
              <ChannelRow ch={c} protocol={protocols.find((p) => p.driver === c.driver)} onView={onView} />
            </div>
          ))}
          {view && !view.error && protocols.length > 0 && (
            <>
              <Separator />
              <NewChannel protocols={protocols} onView={onView} />
            </>
          )}
        </CardContent>
      </Card>
      <BorrowCard onModels={onModels} />
      <Card size="sm">
        <CardHeader>
          <CardTitle>实时翻译模型</CardTitle>
          <CardDescription>
            翻译页能选的模型（渠道里打得开、能做实时翻译的）。选「自动选择」时，按下面的顺序挑第一个支持所选语种的模型。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {models.length === 0 && <div className="text-sm text-muted-foreground">还没有可用的实时翻译模型：给渠道填上密钥，或添加能做实时翻译的模型。</div>}
          {models.map((m) => (
            <ModelRow key={m.name} model={m} names={names} />
          ))}
        </CardContent>
      </Card>
    </div>
  );
}

// toChannel 只取渠道本身的字段交给后端（ChannelView 还带着状态）。
function toChannel(c: ChannelView | Channel): Channel {
  return { id: c.id, name: c.name, driver: c.driver, endpoint: c.endpoint ?? "", models: c.models ?? [] };
}

// abilities 把 driver 声明的能力说成几个词。
function abilities(spec?: Spec | null): string[] {
  if (!spec) return [];
  const out: string[] = [];
  const modes = spec.modes ?? [];
  if (spec.live_translate) out.push("实时翻译");
  if (modes.includes("unary") || modes.includes("stream")) out.push("文本（本机接口可调）");
  else if (!spec.live_translate && modes.includes("duplex")) out.push("实时语音");
  return out;
}

// 一个渠道：名字、协议、地址、密钥，下面是模型列表。改动立即生效，进行中的翻译不打断。
function ChannelRow({ ch, protocol, onView }: { ch: ChannelView; protocol?: Protocol; onView: (v: ChannelsView) => void }) {
  const [error, setError] = useState("");
  const [editing, setEditing] = useState(false);
  const [name, setName] = useState(ch.name);
  const [endpoint, setEndpoint] = useState(ch.endpoint ?? "");
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [modelID, setModelID] = useState("");
  const [api, setApi] = useState("");

  const run = (p: PromiseLike<ChannelsView>, after?: () => void) => {
    setError("");
    Promise.resolve(p)
      .then((v) => {
        onView(v);
        after?.();
      })
      .catch((e) => setError(errMsg(e)));
  };
  const save = (c: Channel, after?: () => void) => run(VoxService.SaveChannel(c), after);
  const models = ch.models ?? [];
  const apis = protocol?.apis ?? [];
  const addModel = () =>
    save({ ...toChannel(ch), models: [...models, { id: modelID.trim(), api }] }, () => {
      setModelID("");
      setApi("");
    });
  const removeModel = (i: number) => save({ ...toChannel(ch), models: models.filter((_, j) => j !== i) });
  const apiTitle = (id?: string) => apis.find((a) => a.id === id)?.title ?? id;

  return (
    <div className="flex flex-col gap-2">
      {editing ? (
        <div className="flex flex-wrap items-center gap-2">
          <Input className="h-8 w-40" placeholder="名字" value={name} onChange={(e) => setName(e.target.value)} />
          <Input
            className="h-8 min-w-0 flex-1"
            placeholder={`地址，留空 = 官方地址 ${protocol?.endpoint ?? ""}`}
            value={endpoint}
            onChange={(e) => setEndpoint(e.target.value)}
          />
          <Button size="sm" disabled={!name.trim()} onClick={() => save({ ...toChannel(ch), name, endpoint }, () => setEditing(false))}>
            保存
          </Button>
          <Button size="sm" variant="ghost" onClick={() => setEditing(false)}>
            取消
          </Button>
        </div>
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">{ch.name}</span>
          <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground">
            {ch.protocol} · {ch.endpoint || "官方地址"}
          </span>
          {confirmDelete ? (
            <>
              <span className="text-xs text-destructive">删掉这个渠道和它的密钥？</span>
              <Button size="sm" variant="destructive" onClick={() => run(VoxService.DeleteChannel(ch.id))}>
                删除
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setConfirmDelete(false)}>
                取消
              </Button>
            </>
          ) : (
            <>
              <Button
                size="sm"
                variant="outline"
                onClick={() => {
                  setName(ch.name);
                  setEndpoint(ch.endpoint ?? "");
                  setEditing(true);
                }}
              >
                编辑
              </Button>
              <Button size="icon" variant="ghost" title="删除渠道" onClick={() => setConfirmDelete(true)}>
                <Trash2 />
              </Button>
            </>
          )}
        </div>
      )}
      <KeyRow ch={ch} run={run} />
      <div className="flex flex-col gap-1">
        {models.length === 0 && <div className="text-xs text-muted-foreground">还没有模型，在下面填模型名添加。</div>}
        {models.map((m, i) => {
          const st = ch.status?.[i];
          const tags = abilities(st?.spec);
          return (
            <div key={m.id} className="flex items-center gap-2">
              <span className="min-w-0 truncate">{m.title || m.id}</span>
              <span className="truncate text-xs text-muted-foreground" title="通过本机接口调用时用的模型名">
                {st?.profile}
              </span>
              {m.api && <span className="text-xs text-muted-foreground">· {apiTitle(m.api)}</span>}
              <div className="ml-auto flex shrink-0 items-center gap-1">
                {st?.unavailable ? (
                  <span className="text-xs text-muted-foreground">{st.unavailable}</span>
                ) : (
                  tags.map((t) => (
                    <Badge key={t} variant="secondary">
                      {t}
                    </Badge>
                  ))
                )}
                <Button size="icon" variant="ghost" title="移除这个模型" onClick={() => removeModel(i)}>
                  <X />
                </Button>
              </div>
            </div>
          );
        })}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Input
          className="h-8 min-w-0 flex-1"
          placeholder="模型名，如 qwen3:8b、gpt-4.1-mini"
          value={modelID}
          onChange={(e) => setModelID(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && modelID.trim() && addModel()}
        />
        {apis.length > 0 && (
          <Choice
            className="h-8 w-56"
            value={api === "" ? AUTO_API : api}
            options={[{ value: AUTO_API, label: "接口：按模型名判断" }, ...apis.map((a) => ({ value: a.id, label: a.title }))]}
            onChange={(v) => setApi(v === AUTO_API ? "" : v)}
          />
        )}
        <Button size="sm" variant="outline" disabled={!modelID.trim()} onClick={addModel}>
          <Plus />
          添加模型
        </Button>
      </div>
      {error && <div className="text-destructive">{error}</div>}
    </div>
  );
}

const AUTO_API = "@auto"; // 下拉框不接受空字符串作值

// 一个渠道的密钥：只说有没有、来自哪里，不回传密钥本身。
function KeyRow({ ch, run }: { ch: ChannelView; run: (p: PromiseLike<ChannelsView>, after?: () => void) => void }) {
  const [editing, setEditing] = useState(false);
  const [value, setValue] = useState("");
  const done = () => {
    setValue("");
    setEditing(false);
  };
  const label =
    ch.keySource === "keyring"
      ? "密钥已保存在系统钥匙串"
      : ch.keySource === "env"
        ? "密钥来自环境变量（开发用）"
        : ch.endpoint
          ? "没填密钥（本机服务可以不填）"
          : "没填密钥";
  return (
    <div className="flex flex-wrap items-center gap-2">
      <span className="text-xs text-muted-foreground">{label}</span>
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
              onKeyDown={(e) => e.key === "Enter" && value && run(VoxService.SetChannelKey(ch.id, value), done)}
            />
            <Button size="sm" onClick={() => run(VoxService.SetChannelKey(ch.id, value), done)} disabled={!value}>
              保存
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setEditing(false)}>
              取消
            </Button>
          </>
        ) : (
          <>
            <Button size="sm" variant="outline" onClick={() => setEditing(true)}>
              {ch.keySource === "keyring" ? "更换密钥" : "填写密钥"}
            </Button>
            {ch.keySource === "keyring" && (
              <Button size="sm" variant="ghost" onClick={() => run(VoxService.DeleteChannelKey(ch.id))}>
                删除密钥
              </Button>
            )}
          </>
        )}
      </div>
    </div>
  );
}

// 新建渠道：选协议，地址留空 = 官方地址并带上已知模型；自定义地址建好后手填模型名。
function NewChannel({ protocols, onView }: { protocols: Protocol[]; onView: (v: ChannelsView) => void }) {
  const [driver, setDriver] = useState(protocols[0]?.driver ?? "");
  const [name, setName] = useState("");
  const [endpoint, setEndpoint] = useState("");
  const [error, setError] = useState("");
  const p = protocols.find((x) => x.driver === driver);
  const add = () => {
    if (!p) return;
    const ep = endpoint.trim();
    const models: ChannelModel[] = ep ? [] : (p.models ?? []).map((m) => ({ id: m.id, title: m.title }));
    setError("");
    VoxService.SaveChannel({ id: "", name: name.trim() || p.name, driver, endpoint: ep, models })
      .then((v) => {
        onView(v);
        setName("");
        setEndpoint("");
      })
      .catch((e) => setError(errMsg(e)));
  };
  return (
    <div className="flex flex-col gap-2">
      <div className="font-medium">新建渠道</div>
      <div className="flex flex-wrap items-center gap-2">
        <Choice
          className="h-8 w-40"
          value={driver}
          options={protocols.map((x) => ({ value: x.driver, label: x.name }))}
          onChange={setDriver}
        />
        <Input className="h-8 w-40" placeholder={p ? `名字（缺省「${p.name}」）` : "名字"} value={name} onChange={(e) => setName(e.target.value)} />
        <Input
          className="h-8 min-w-0 flex-1"
          placeholder={`地址，留空 = 官方地址 ${p?.endpoint ?? ""}`}
          value={endpoint}
          onChange={(e) => setEndpoint(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && add()}
        />
        <Button size="sm" onClick={add} disabled={!p}>
          添加
        </Button>
      </div>
      <div className="text-xs text-muted-foreground">
        地址留空用官方地址，自动带上已知模型；自定义地址（本机 Ollama、反代、兼容服务）建好后在渠道里手填模型名，本机服务可以不填密钥。
      </div>
      {error && <div className="text-destructive">{error}</div>}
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
  const extra = (t.text_targets?.length ?? 0) - (t.targets?.length ?? 0);
  const text = t.text_only
    ? `；只开字幕时只出文字、不生成译音${extra > 0 ? `，还能多译 ${extra} 种` : ""}`
    : m.audioOut
      ? "；只开字幕时也会生成译音"
      : "";
  return `${src}；${dst}${text}`;
}

function ModelRow({ model, names }: { model: Model; names: Names }) {
  return (
    <div className="flex flex-col gap-0.5 text-sm">
      <div className="flex items-center gap-2">
        <span className="font-medium">{modelLabel(model)}</span>
        <Badge variant={model.unavailable ? "outline" : "secondary"} className="ml-auto">
          {model.unavailable ? "不可用" : "可用"}
        </Badge>
      </div>
      <div className="text-xs text-muted-foreground">{model.unavailable || describe(model, names)}</div>
    </div>
  );
}
