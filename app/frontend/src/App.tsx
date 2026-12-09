import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Events } from "@wailsio/runtime";
import { ArrowLeft, RefreshCw, Settings as SettingsIcon, VolumeX } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { AppSettings, AudioStatus, HotkeyStatus, OverlayConfig, OverlaySupport, PluginLinks } from "../bindings/github.com/w23x0/Vox/app";
import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Config as PipelineConfig, Language, Model, Status } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Snapshot } from "../bindings/github.com/w23x0/Vox/app/captionfeed/models";
import type { Device, Program } from "../bindings/github.com/w23x0/Vox/app/audio/models";
import type { Config as VRChatConfig } from "../bindings/github.com/w23x0/Vox/app/vrchat/models";
import * as AppEvents from "../bindings/events";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Field, FieldLabel } from "@/components/ui/field";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Choice } from "@/components/choice";
import OverlaySettings from "./OverlaySettings";
import VRChatSettings from "./VRChatSettings";
import HotkeySettings from "./HotkeySettings";
import ModelSettings from "./ModelSettings";
import ApiSettings from "./ApiSettings";
import PluginSettings from "./PluginSettings";
import { Switch } from "@/components/ui/switch";
import { autoPick, canSource, canTarget, makeNames, modelLabel, sourceUniverse, targetUniverse, usable, why, whyModel, type Names } from "./lang";

// —— 主窗口字幕记录 ——
// 后端推来的是"同一句话的完整快照"，按 ID 覆盖即可；译文用 ref 挂到对应原文那一行。
type Row = { source?: string; target?: string; done: boolean };
type Board = { order: string[]; rows: Record<string, Row>; alias: Record<string, string> };
const emptyBoard = (): Board => ({ order: [], rows: {}, alias: {} });
const MAX_ROWS = 80;

function applyCaption(b: Board, c: Snapshot): Board {
  const rowId = c.role === "source" ? c.id : c.ref || b.alias[c.id] || c.id;
  const rows = { ...b.rows };
  let order = b.order;
  const row: Row = { ...(rows[rowId] ?? { done: false }) };
  if (!rows[rowId]) order = [...order, rowId];
  if (c.role === "source") row.source = c.text;
  else {
    row.target = c.text;
    row.done = c.final;
  }
  rows[rowId] = row;
  const alias = c.role === "target" ? { ...b.alias, [c.id]: rowId } : b.alias;
  if (order.length > MAX_ROWS) {
    for (const id of order.slice(0, order.length - MAX_ROWS)) delete rows[id];
    order = order.slice(-MAX_ROWS);
  }
  return { order, rows, alias };
}

// —— 设置 ——
// 设置由 Go 后端存（app/settings.go），这里只读写绑定。旧版存在 localStorage 的设置，第一次加载时交给后端迁移一次。
const LEGACY_KEY = "vox.settings";
function legacySettings(): string {
  try {
    return localStorage.getItem(LEGACY_KEY) ?? "";
  } catch {
    return "";
  }
}
function dropLegacySettings() {
  try {
    localStorage.removeItem(LEGACY_KEY);
  } catch {
    /* 忽略 */
  }
}

const stateText: Record<string, string> = {
  connecting: "连接中",
  running: "翻译中",
  reconnecting: "重连中",
  stopped: "已停止",
  error: "出错",
};
const isActive = (s?: Status) => !!s && ["connecting", "running", "reconnecting"].includes(s.state);
const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function App() {
  const [langs, setLangs] = useState<Language[]>([]);
  const [models, setModels] = useState<Model[]>([]);
  // 主界面只放每次都要用的；配一次就不常动的东西收进「设置」。view 是 "main" 或设置里的某一节。
  const [view, setView] = useState<View>("main");
  // 音频服务（PipeWire / PulseAudio）是否连着。没查到之前当作连着，免得启动时闪一下提示。
  const [audio, setAudio] = useState<AudioStatus>({ ok: true, detail: "" });
  const [settings, setSettings] = useState<AppSettings | null>(null);
  const [status, setStatus] = useState<Partial<Record<Kind, Status>>>({});
  const [boards, setBoards] = useState<Record<string, Board>>({ listen: emptyBoard(), speak: emptyBoard() });
  const overlay = useOverlay();
  const vrchat = useVRChat(settings?.vrchat);
  const hotkeys = useHotkeys();
  const links = usePluginLinks();

  useEffect(() => {
    VoxService.LoadSettings(legacySettings())
      .then((s) => {
        setSettings(s);
        dropLegacySettings(); // 后端已有设置文件（迁移过了，或本来就有），旧的不再需要
      })
      .catch((e) => console.error("读取设置失败", e));
    VoxService.Options().then((o) => setLangs(o.languages ?? []));
    VoxService.Models().then((m) => setModels(m ?? []));
    // 先订阅再查询：两者之间刚好连上也不会漏掉。
    const offAudio = Events.On(AppEvents.Audio, (ev) => setAudio(ev.data));
    VoxService.AudioStatus().then(setAudio);
    const offStatus = Events.On(AppEvents.Status, (ev) => setStatus((s) => ({ ...s, [ev.data.kind]: ev.data })));
    // 字幕总线上的快照：主窗口只显示两条流水线自己的路（插件推来的字幕在悬浮窗和本机字幕页里显示）。
    const offCaption = Events.On(AppEvents.Caption, (ev) => {
      const c = ev.data;
      if (c.stream !== Kind.Listen && c.stream !== Kind.Speak) return;
      setBoards((b) => ({ ...b, [c.stream]: applyCaption(b[c.stream], c) }));
    });
    return () => {
      offAudio();
      offStatus();
      offCaption();
    };
  }, []);

  // 渠道、密钥、借来的电脑变了，可用的模型跟着变。
  const onModels = () => VoxService.Models().then((m) => setModels(m ?? []));
  const names = makeNames(langs);
  const ready = usable(models).length > 0;

  // 改一条流水线的设置：界面先变，再交给后端保存（热键开始翻译也用后端存的这份）。
  const updatePipe = (kind: Kind, patch: Partial<PipelineConfig>) => {
    if (!settings) return;
    const key = kind === Kind.Listen ? "listen" : "speak";
    const cfg = { ...settings[key], ...patch };
    setSettings({ ...settings, [key]: cfg });
    VoxService.SetPipelineSettings(cfg).catch((e) => console.error(errMsg(e)));
  };
  const updateListen = (patch: Partial<PipelineConfig>) => updatePipe(Kind.Listen, patch);
  const updateSpeak = (patch: Partial<PipelineConfig>) => updatePipe(Kind.Speak, patch);

  const overlayOff = !overlay.support?.supported;
  const overlayOn = !!overlay.cfg?.enabled && !overlayOff;
  if (!settings) return <div className="h-screen bg-muted/40" />;
  const { listen, speak } = settings;

  return (
    <div className="flex h-screen flex-col gap-3 bg-muted/40 p-4">
      <header className="flex flex-wrap items-center justify-between gap-3">
        {view === "main" ? (
          <h1 className="text-base font-semibold">Vox 实时翻译</h1>
        ) : (
          <Button variant="ghost" size="sm" onClick={() => setView("main")}>
            <ArrowLeft />
            返回翻译
          </Button>
        )}
        <div className="flex items-center gap-3">
          <button
            className={ready ? "text-sm text-muted-foreground hover:underline" : "text-sm text-destructive hover:underline"}
            onClick={() => setView("models")}
          >
            {ready ? `可用的翻译模型 ${usable(models).length} 个` : "还没有可用的翻译模型"}
          </button>
          {view === "main" && (
            <Button variant="outline" size="sm" onClick={() => setView("models")}>
              <SettingsIcon />
              设置
            </Button>
          )}
        </div>
      </header>
      {!audio.ok && <AudioBanner detail={audio.detail} />}
      {view === "main" ? (
        <div className="grid min-h-0 flex-1 grid-cols-2 gap-3">
          <Panel
            kind={Kind.Listen}
            title="听懂别人"
            hint="抓某个程序的声音，翻成你听得懂的语言"
            models={models}
            langs={langs}
            names={names}
            model={listen.model}
            onModel={(model) => updateListen({ model })}
            src={listen.source}
            dst={listen.target}
            onLang={(source, target) => updateListen({ source, target })}
            device={listen.program}
            onDevice={(program) => updateListen({ program })}
            status={status[Kind.Listen]}
            board={boards.listen}
            onClear={() => setBoards((b) => ({ ...b, listen: emptyBoard() }))}
            keyReady={ready}
            audioOK={audio.ok}
            captions={listen.captions}
            audio={listen.audio}
            outputs={
              <>
                <Output
                  label="字幕"
                  hint="译文显示在下面，也送给悬浮字幕"
                  checked={listen.captions}
                  disabled={isActive(status[Kind.Listen])}
                  onChange={(captions) => updateListen({ captions })}
                />
                <Output
                  label="耳机"
                  hint="译音播到系统默认的输出设备"
                  checked={listen.audio}
                  disabled={isActive(status[Kind.Listen])}
                  onChange={(audio) => updateListen({ audio })}
                />
                <Output
                  label="悬浮字幕"
                  hint={overlayOff ? overlay.support?.reason || "当前桌面不支持" : "叠在所有窗口上面，包括全屏游戏和视频"}
                  checked={overlayOn}
                  disabled={overlayOff || !overlay.cfg}
                  onChange={(v) => overlay.cfg && overlay.change({ ...overlay.cfg, enabled: v })}
                  onSettings={() => setView("overlay")}
                />
                <PluginOutputs links={links} kind={Kind.Listen} onSettings={() => setView("plugins")} />
              </>
            }
          />
          <Panel
            kind={Kind.Speak}
            title="让别人听懂我"
            hint="把你说的话翻译后送出去"
            models={models}
            langs={langs}
            names={names}
            model={speak.model}
            onModel={(model) => updateSpeak({ model })}
            src={speak.source}
            dst={speak.target}
            onLang={(source, target) => updateSpeak({ source, target })}
            device={speak.mic}
            onDevice={(mic) => updateSpeak({ mic })}
            status={status[Kind.Speak]}
            board={boards.speak}
            onClear={() => setBoards((b) => ({ ...b, speak: emptyBoard() }))}
            keyReady={ready}
            audioOK={audio.ok}
            captions={speak.captions}
            audio={speak.audio}
            outputs={
              <>
                <Output
                  label="字幕"
                  hint="译文显示在下面，也送给 VRChat 聊天框和悬浮字幕"
                  checked={speak.captions}
                  disabled={isActive(status[Kind.Speak])}
                  onChange={(captions) => updateSpeak({ captions })}
                />
                <Output
                  label="Vox 虚拟麦克风"
                  hint="在 Discord、游戏里把它选为输入设备，对方听到译后的声音"
                  checked={speak.audio}
                  disabled={isActive(status[Kind.Speak])}
                  onChange={(audio) => updateSpeak({ audio })}
                />
                <Output
                  label="VRChat 聊天框"
                  hint={
                    vrchat.error ||
                    (vrchat.cfg?.enabled && !vrchat.cfg.speak ? "设置里没勾「我说的话的译文」，不会发" : "译文显示在你头顶的聊天框里")
                  }
                  warn={!!vrchat.error}
                  checked={!!vrchat.cfg?.enabled}
                  disabled={!vrchat.cfg}
                  onChange={(v) => vrchat.cfg && vrchat.change({ ...vrchat.cfg, enabled: v })}
                  onSettings={() => setView("vrchat")}
                />
                <Output
                  label="悬浮字幕"
                  hint={overlayOn ? "我说的也显示在悬浮字幕里" : "先在左边打开悬浮字幕"}
                  checked={!!overlay.cfg?.includeSpeak && overlayOn}
                  disabled={!overlayOn || !overlay.cfg}
                  onChange={(v) => overlay.cfg && overlay.change({ ...overlay.cfg, includeSpeak: v })}
                  onSettings={() => setView("overlay")}
                />
                <PluginOutputs links={links} kind={Kind.Speak} onSettings={() => setView("plugins")} />
              </>
            }
          />
        </div>
      ) : (
        <Tabs orientation="vertical" value={view} onValueChange={(v) => setView(v as View)} className="min-h-0 flex-1 gap-4">
          <TabsList variant="line" className="w-32 shrink-0 items-stretch">
            <NavGroup>先配好</NavGroup>
            <TabsTrigger value="models">模型</TabsTrigger>
            <NavGroup>送到哪里</NavGroup>
            <TabsTrigger value="overlay">悬浮字幕</TabsTrigger>
            <TabsTrigger value="vrchat">VRChat 聊天框</TabsTrigger>
            <TabsTrigger value="plugins">插件</TabsTrigger>
            <NavGroup>其它</NavGroup>
            <TabsTrigger value="hotkeys">热键</TabsTrigger>
            <TabsTrigger value="api">接口</TabsTrigger>
          </TabsList>
          <TabsContent value="models" className="min-h-0 overflow-y-auto">
            <ModelSettings models={models} names={names} onModels={onModels} />
          </TabsContent>
          <TabsContent value="overlay" className="min-h-0 overflow-y-auto">
            <OverlaySettings {...overlay} />
          </TabsContent>
          <TabsContent value="vrchat" className="min-h-0 overflow-y-auto">
            <VRChatSettings {...vrchat} />
          </TabsContent>
          <TabsContent value="plugins" className="min-h-0 overflow-y-auto">
            <PluginSettings />
          </TabsContent>
          <TabsContent value="hotkeys" className="min-h-0 overflow-y-auto">
            <HotkeySettings {...hotkeys} />
          </TabsContent>
          <TabsContent value="api" className="min-h-0 overflow-y-auto">
            <ApiSettings />
          </TabsContent>
        </Tabs>
      )}
    </div>
  );
}

// 设置里的各节。顺序按用的先后：先配模型，再定字送到哪里，热键和接口最后。
type Section = "models" | "overlay" | "vrchat" | "plugins" | "hotkeys" | "api";
type View = "main" | Section;

function NavGroup({ children }: { children: ReactNode }) {
  return <div className="px-1.5 pt-3 pb-1 text-xs text-muted-foreground first:pt-0">{children}</div>;
}

// Output 是面板里「送到」的一行：这一路的结果去哪儿，每行一个开关。
// 字幕、译音（耳机 / 虚拟麦克风）在开始时生效，翻译中不能改；细节（样式、地址、名单）点「设置」进对应一节。
function Output(p: {
  label: string;
  hint: string;
  warn?: boolean;
  checked?: boolean;
  disabled?: boolean;
  onChange?: (v: boolean) => void;
  onSettings?: () => void;
}) {
  return (
    <div className="flex min-h-8 items-center gap-3">
      {p.onChange ? (
        <Switch checked={!!p.checked} disabled={p.disabled} onCheckedChange={p.onChange} />
      ) : (
        <span className="w-8 shrink-0 text-center text-xs text-muted-foreground">一直</span>
      )}
      <div className="min-w-0 flex-1">
        <div className="text-sm">{p.label}</div>
        <div className={p.warn ? "text-xs break-words text-destructive" : "text-xs text-muted-foreground"}>{p.hint}</div>
      </div>
      {p.onSettings && (
        <Button variant="ghost" size="sm" className="text-muted-foreground" onClick={p.onSettings}>
          设置
        </Button>
      )}
    </div>
  );
}

// 接到流水线上的插件：订阅了字幕的插件（经本机接口），跟着 pluginLinks 事件更新。
function usePluginLinks() {
  const [links, setLinks] = useState<PluginLinks>({ outputs: [], inputs: [] });
  useEffect(() => {
    const off = Events.On(AppEvents.PluginLinks, (ev) => setLinks(ev.data));
    VoxService.PluginLinks().then(setLinks);
    return off;
  }, []);
  return links;
}

// PluginOutputs 列出订阅了这一路字幕的插件：插件自己连上来、自己决定收哪几路，这里只显示，开关在插件那边（或「插件」设置里启停）。
function PluginOutputs({ links, kind, onSettings }: { links: PluginLinks; kind: Kind; onSettings: () => void }) {
  const mine = (links.outputs ?? []).filter((o) => !o.streams?.length || o.streams.includes(kind));
  return (
    <>
      {mine.map((o) => (
        <Output key={o.name} label={`插件：${o.name}`} hint="插件已连上，正在收这一路的字幕" onSettings={onSettings} />
      ))}
    </>
  );
}

// 悬浮字幕：设置由后端存、启动时后端自己应用（不等主窗口）。这里读当前生效的设置，并跟着 overlay 事件更新
// （全局热键切换、样式校正都会推过来）；每改一项交给后端应用并保存。
function useOverlay() {
  const [support, setSupport] = useState<OverlaySupport | null>(null);
  const [cfg, setCfg] = useState<OverlayConfig | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    VoxService.OverlaySupport().then(setSupport);
    const off = Events.On(AppEvents.Overlay, (ev) => setCfg(ev.data));
    VoxService.OverlayConfig().then((c) => setCfg((cur) => cur ?? c));
    return off;
  }, []);

  const change = (next: OverlayConfig) => {
    setError("");
    setCfg(next);
    VoxService.SetOverlay(next)
      .then(setCfg)
      .catch((e) => setError(errMsg(e)));
  };
  return { support, cfg, error, change };
}

// 全局热键：启用过的话后端启动时自己重新绑定，按键也由后端直接执行。这里只显示状态、启用 / 停用。
// 绑定要等桌面对话框，期间 busy。
function useHotkeys() {
  const [status, setStatus] = useState<HotkeyStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const enable = () => {
    setError("");
    setBusy(true);
    VoxService.EnableHotkeys()
      .then(setStatus)
      .catch((e) => setError(errMsg(e)))
      .finally(() => setBusy(false));
  };

  useEffect(() => {
    const off = Events.On(AppEvents.Hotkeys, (ev) => setStatus(ev.data));
    VoxService.HotkeyStatus().then(setStatus);
    return off;
  }, []);

  const disable = () => {
    setError("");
    VoxService.DisableHotkeys().then(setStatus);
  };
  const configure = () => {
    setError("");
    VoxService.ConfigureHotkeys().catch((e) => setError(errMsg(e)));
  };
  return { status, busy, error, enable, disable, configure };
}

// VRChat 聊天框输出：设置由后端存、启动时后端自己应用。主窗口加载时把保存的设置再应用一次，拿到实际生效的设置
// 和连不上的原因（同一份设置重复应用没有副作用）；之后每改一项交给后端应用并保存。
function useVRChat(saved: VRChatConfig | undefined) {
  const [cfg, setCfg] = useState<VRChatConfig | null>(null);
  const [error, setError] = useState("");

  const push = useCallback(
    (next: VRChatConfig) =>
      VoxService.SetVRChatSettings(next)
        .then(setCfg)
        .catch((e) => {
          setCfg({ ...next, enabled: false });
          setError(errMsg(e));
        }),
    [],
  );

  const loaded = useRef(false);
  useEffect(() => {
    if (saved && !loaded.current) {
      loaded.current = true;
      push(saved);
    }
  }, [saved]);

  const change = (next: VRChatConfig) => {
    setError("");
    setCfg(next);
    push(next);
  };
  return { cfg, error, change };
}

// 音频服务不可用时的常驻提示。后台一直在重连，连上后提示自动消失、列表自动刷新。
function AudioBanner({ detail }: { detail: string }) {
  return (
    <div role="alert" className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm text-destructive">
      <VolumeX className="mt-0.5 size-4 shrink-0" />
      <div>
        <div className="font-medium">音频服务不可用</div>
        <div className="text-xs text-destructive/80">
          没有连上 PipeWire / PulseAudio，暂时无法采集和播放。正在后台自动重连，服务起来后会自动恢复。
        </div>
        {detail && <div className="mt-1 text-xs break-all text-muted-foreground">{detail}</div>}
      </div>
    </div>
  );
}

type PanelProps = {
  kind: Kind;
  title: string;
  hint: string;
  models: Model[];
  langs: Language[];
  names: Names;
  model: string;
  onModel: (m: string) => void;
  src: string;
  dst: string;
  onLang: (src: string, dst: string) => void;
  device: string;
  onDevice: (id: string) => void;
  status?: Status;
  board: Board;
  onClear: () => void;
  keyReady: boolean;
  audioOK: boolean;
  captions: boolean; // 输出开关：字幕
  audio: boolean; // 输出开关：译音（耳机 / 虚拟麦克风）
  outputs: ReactNode; // 「送到」：这一路的结果去哪儿
};

const badgeVariant = (s?: Status) =>
  s?.state === "error" ? "destructive" : s?.state === "running" ? "default" : isActive(s) ? "secondary" : "outline";

function Panel(p: PanelProps) {
  const listen = p.kind === Kind.Listen;
  const [devices, setDevices] = useState<(Program | Device)[]>([]);
  const [error, setError] = useState("");
  // 刷新列表的错误单独放：音频服务不可用时顶部已有提示，这里不再重复。
  const [listError, setListError] = useState("");
  const active = isActive(p.status);

  const refresh = useCallback(() => {
    const req = listen ? VoxService.Programs() : VoxService.Microphones();
    req
      .then((list) => {
        setDevices(list ?? []);
        setListError("");
      })
      .catch((e) => setListError(errMsg(e)));
  }, [listen]);
  useEffect(refresh, [refresh]);

  // 音频服务恢复后自动刷新列表，并清掉断开期间「开始」留下的错误（正在跑的流水线有自己的状态，不动）。
  const wasAudioOK = useRef(p.audioOK);
  useEffect(() => {
    if (p.audioOK && !wasAudioOK.current) {
      if (!active) setError("");
      refresh();
    }
    wasAudioOK.current = p.audioOK;
  }, [p.audioOK]);

  // 状态事件里的错误优先展示（会话中途断开、重连失败等）。
  useEffect(() => {
    if (p.status?.state === "error") setError(p.status.detail || "未知错误");
  }, [p.status]);

  const start = () => {
    setError("");
    VoxService.Start({
      kind: p.kind,
      program: listen ? p.device : "",
      mic: listen ? "" : p.device,
      source: p.src,
      target: p.dst,
      model: p.model,
      captions: p.captions,
      audio: p.audio,
    }).catch((e) => setError(errMsg(e)));
  };

  const scroller = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const el = scroller.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [p.board]);

  const label = (d: Program | Device) =>
    "detail" in d ? `${d.name}${d.detail ? " — " + d.detail : ""}` : `${d.name}${d.default ? "（默认）" : ""}`;
  // 下拉框不接受空字符串作值，「系统默认麦克风」用一个占位值代替。
  const DEFAULT_MIC = "@default";
  const deviceOptions = [
    ...(listen ? [] : [{ value: DEFAULT_MIC, label: "系统默认麦克风" }]),
    ...(p.device !== "" && !devices.some((d) => d.id === p.device) ? [{ value: p.device, label: `${p.device}（当前没有声音）` }] : []),
    ...devices.map((d) => ({ value: d.id, label: label(d) })),
  ];
  // 模型和语种的选项：内核报了什么能力就列什么，做不到的置灰并写明原因（判断见 lang.ts）。
  const chosen = p.models.find((m) => m.name === p.model);
  const candidates = chosen ? [chosen] : usable(p.models);
  const picked = chosen ?? autoPick(p.models, p.src, p.dst, p.audio, p.names);
  const noModel = usable(p.models).length === 0 ? "没有可用的模型" : "";
  // 存着的模型不在列表里了（渠道没填密钥、被删掉，或不能做实时翻译）：照样显示出来，说明原因，不悄悄换成别的。
  const missing = p.model !== "" && !chosen;
  const srcOptions = sourceUniverse(p.models, p.langs).map((c) => {
    const ok = candidates.some((m) => canSource(m.translate, c));
    const note = noModel || (ok ? "" : chosen ? `（${why(chosen.translate, c, p.dst, p.names)}）` : "（可用的模型都不支持）");
    return { value: c, label: p.names(c), disabled: !!noModel || !ok, note: noModel ? "" : note };
  });
  const dstOptions = targetUniverse(p.models, p.langs).map((c) => {
    const ok = candidates.some((m) => canTarget(m.translate, c));
    const note = ok ? "" : chosen ? `（${modelLabel(chosen)}不支持）` : "（可用的模型都不支持）";
    return { value: c, label: p.names(c), disabled: !!noModel || !ok, note: noModel ? "" : note };
  });
  const AUTO_MODEL = "@auto"; // 下拉框不接受空字符串作值
  const modelOptions = [
    { value: AUTO_MODEL, label: "自动选择", note: picked && !chosen && !missing ? `（将用${modelLabel(picked)}）` : "" },
    ...(missing ? [{ value: p.model, label: p.model, disabled: true, note: "（现在用不了）" }] : []),
    ...p.models.map((m) => {
      const reason = m.unavailable || whyModel(m, p.src, p.dst, p.audio, p.names);
      return { value: m.name, label: modelLabel(m), disabled: !!reason, note: reason ? `（${reason}）` : "" };
    }),
  ];
  // 指定的模型或自动选中的模型做不到这对语种时，在按钮旁边说明。
  const pairProblem = !p.captions && !p.audio
    ? "字幕和译音至少要开一个"
    : missing
      ? "所选模型现在用不了（渠道没填密钥、已删除，或不能做实时翻译），请换一个"
      : noModel
        ? ""
        : chosen
          ? chosen.unavailable || whyModel(chosen, p.src, p.dst, p.audio, p.names)
          : picked
            ? ""
            : `可用的模型里，没有能把${p.names(p.src)}译成${p.names(p.dst)}的`;
  const noList = picked && picked.translate && !picked.translate.targets?.length;

  return (
    <Card className="min-h-0">
      <CardHeader>
        <CardTitle>{p.title}</CardTitle>
        <CardDescription>{p.hint}</CardDescription>
        <CardAction>
          <Badge variant={badgeVariant(p.status)}>{p.status ? stateText[p.status.state] : "未开始"}</Badge>
        </CardAction>
      </CardHeader>
      <CardContent className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto">
        <div className="grid grid-cols-2 gap-3">
          <Field>
            <FieldLabel>源语言</FieldLabel>
            <Choice value={p.src} options={srcOptions} disabled={active} onChange={(v) => p.onLang(v, p.dst)} />
          </Field>
          <Field>
            <FieldLabel>目标语言</FieldLabel>
            <Choice value={p.dst} options={dstOptions} disabled={active} onChange={(v) => p.onLang(p.src, v)} />
          </Field>
          <Field className="col-span-2">
            <FieldLabel>模型</FieldLabel>
            <Choice
              value={p.model === "" ? AUTO_MODEL : p.model}
              options={modelOptions}
              disabled={active}
              onChange={(v) => p.onModel(v === AUTO_MODEL ? "" : v)}
            />
          </Field>
          <Field className="col-span-2">
            <FieldLabel>{listen ? "要抓的程序" : "麦克风"}</FieldLabel>
            <div className="flex gap-2">
              <Choice
                value={p.device === "" ? (listen ? null : DEFAULT_MIC) : p.device}
                options={deviceOptions}
                placeholder="请选择正在出声的程序"
                disabled={active}
                onChange={(v) => p.onDevice(v === DEFAULT_MIC ? "" : v)}
                className="min-w-0 flex-1"
              />
              <Button variant="outline" size="icon" onClick={refresh} disabled={active} title="刷新列表">
                <RefreshCw />
              </Button>
            </div>
          </Field>
        </div>

        <div className="flex flex-col gap-1">
          <div className="text-xs font-medium text-muted-foreground">送到</div>
          {p.outputs}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {active ? (
            <Button variant="destructive" onClick={() => VoxService.Stop(p.kind)}>
              停止
            </Button>
          ) : (
            <Button onClick={start} disabled={!p.keyReady || !!pairProblem || (listen && !p.device)}>
              开始
            </Button>
          )}
          <Button variant="outline" onClick={p.onClear} disabled={p.board.order.length === 0}>
            清空字幕
          </Button>
          {active && p.status?.route && <RouteLine route={p.status.route} />}
          {!active && pairProblem && <span className="text-xs text-destructive">{pairProblem}</span>}
          {!active && !pairProblem && noList && (
            <span className="text-xs text-muted-foreground">{modelLabel(picked!)}没有公布支持的语种列表，所选语种不保证能用</span>
          )}
          {p.status?.state === "reconnecting" && p.status.detail && (
            <span className="text-xs text-muted-foreground">{p.status.detail}</span>
          )}
        </div>
        {(error || (p.audioOK && listError)) && (
          <div className="text-sm break-words whitespace-pre-wrap text-destructive">{error || listError}</div>
        )}

        <div ref={scroller} className="flex min-h-32 flex-1 flex-col gap-3 overflow-y-auto border-t pt-3">
          {p.board.order.length === 0 && <div className="mt-6 text-center text-sm text-muted-foreground">字幕会显示在这里</div>}
          {p.board.order.map((id) => {
            const r = p.board.rows[id];
            return (
              <div key={id}>
                {r.source && <div className="text-xs text-muted-foreground">{r.source}</div>}
                {r.target && <div className={r.done ? "text-[15px] leading-relaxed" : "text-[15px] leading-relaxed text-foreground/70"}>{r.target}</div>}
              </div>
            );
          })}
        </div>
      </CardContent>
    </Card>
  );
}

// RouteLine 告诉用户模型是谁在调：哪台机器、走哪条路（安全等级）、哪家厂商。
// 经别人的节点时对方能看到内容，用醒目的颜色。
function RouteLine({ route }: { route: NonNullable<Status["route"]> }) {
  // 名单里起过名字的机器显示名字，没起过的显示身份前几位。
  const machine = route.node ? route.machine || `机器 ${route.node.slice(0, 8)}…` : route.machine;
  const warn = route.security === "other" || route.security === "unknown";
  return (
    <span className={warn ? "text-xs text-amber-600" : "text-xs text-muted-foreground"} title={`${route.model}${route.node ? "\n" + route.node : ""}`}>
      {machine} · {route.path} {route.channel}
    </span>
  );
}
