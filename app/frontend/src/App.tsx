import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Events } from "@wailsio/runtime";
import { ArrowLeft, RefreshCw, Settings as SettingsIcon, VolumeX } from "lucide-react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { AudioStatus, BorrowedMachine, HotkeyStatus, OverlayConfig, OverlaySupport, VendorKey } from "../bindings/github.com/w23x0/Vox/app";
import type { Style } from "../bindings/github.com/w23x0/Vox/app/captionstyle/models";
import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Caption, Language, Model, Status } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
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
import ModelSettings, { keysSummary } from "./ModelSettings";
import ApiSettings from "./ApiSettings";
import { Switch } from "@/components/ui/switch";
import { asHeard } from "./remote";
import { autoPick, canSource, canTarget, makeNames, sourceUniverse, targetUniverse, usable, why, type Names } from "./lang";

// —— 主窗口字幕记录 ——
// 后端推来的是"同一句话的完整快照"，按 ID 覆盖即可；译文用 ref 挂到对应原文那一行。
// from 是别的机器推过来的字的说话人（见 remote.ts），本机的字没有。
type Row = { source?: string; target?: string; done: boolean; from?: string };
type Board = { order: string[]; rows: Record<string, Row>; alias: Record<string, string> };
const emptyBoard = (): Board => ({ order: [], rows: {}, alias: {} });
const MAX_ROWS = 80;

function applyCaption(b: Board, c: Caption): Board {
  const rowId = c.role === "source" ? c.id : c.ref || b.alias[c.id] || c.id;
  const rows = { ...b.rows };
  let order = b.order;
  const row: Row = { ...(rows[rowId] ?? { done: false }) };
  if (!rows[rowId]) order = [...order, rowId];
  if (c.from) row.from = c.from;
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

// —— 设置记忆（localStorage，只是便利，读写失败就当没有）——
// 悬浮字幕的 style 缺省（从没改过）时由 Go 给默认样式。
export type SavedOverlay = { enabled: boolean; includeSpeak: boolean; style?: Style };
type Settings = {
  listenSrc: string;
  listenDst: string;
  speakSrc: string;
  speakDst: string;
  program: string;
  mic: string;
  listenModel?: string; // 用哪个模型（profile 名），空 = 按语种自动选
  speakModel?: string;
  overlay: SavedOverlay; // Go 侧不存设置，每次启动由这里推过去
  vrchat?: VRChatConfig; // 同上；从没存过时取 Go 的默认设置
  hotkeys?: boolean; // 用户启用过全局热键：启动时自动重新绑定（桌面记得按键，一般不再弹框）
};
const defaults: Settings = {
  listenSrc: "auto",
  listenDst: "zh",
  speakSrc: "auto",
  speakDst: "en",
  program: "",
  mic: "",
  overlay: { enabled: false, includeSpeak: false },
};
function loadSettings(): Settings {
  try {
    const saved = JSON.parse(localStorage.getItem("vox.settings") || "{}");
    return { ...defaults, ...saved, overlay: { ...defaults.overlay, ...saved.overlay } };
  } catch {
    return defaults;
  }
}
function saveSettings(s: Settings) {
  try {
    localStorage.setItem("vox.settings", JSON.stringify(s));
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
  const [keys, setKeys] = useState<VendorKey[]>([]);
  const [models, setModels] = useState<Model[]>([]);
  // 主界面只放每次都要用的；配一次就不常动的东西收进「设置」。view 是 "main" 或设置里的某一节。
  const [view, setView] = useState<View>("main");
  // 音频服务（PipeWire / PulseAudio）是否连着。没查到之前当作连着，免得启动时闪一下提示。
  const [audio, setAudio] = useState<AudioStatus>({ ok: true, detail: "" });
  const [settings, setSettings] = useState<Settings>(loadSettings);
  const [status, setStatus] = useState<Partial<Record<Kind, Status>>>({});
  const [boards, setBoards] = useState<Record<string, Board>>({ listen: emptyBoard(), speak: emptyBoard() });
  // 借来的机器里能收字的（对方签的凭证带送字权限），在「让别人听懂我」里列成「送到」的开关。
  const [borrowed, setBorrowed] = useState<BorrowedMachine[]>([]);
  const overlay = useOverlay(settings.overlay, (o) => update({ overlay: o }));
  const vrchat = useVRChat(settings.vrchat, (v) => update({ vrchat: v }));
  const hotkeys = useHotkeys(!!settings.hotkeys, (on) => update({ hotkeys: on }));

  useEffect(() => {
    VoxService.Options().then((o) => setLangs(o.languages ?? []));
    VoxService.Keys().then((k) => setKeys(k ?? []));
    VoxService.Models().then((m) => setModels(m ?? []));
    // 先订阅再查询：两者之间刚好连上也不会漏掉。
    const offAudio = Events.On(AppEvents.Audio, (ev) => setAudio(ev.data));
    VoxService.AudioStatus().then(setAudio);
    const offStatus = Events.On(AppEvents.Status, (ev) => setStatus((s) => ({ ...s, [ev.data.kind]: ev.data })));
    const offCaption = Events.On(AppEvents.Caption, (ev) => {
      const c = asHeard(ev.data);
      setBoards((b) => ({ ...b, [c.kind]: applyCaption(b[c.kind], c) }));
    });
    return () => {
      offAudio();
      offStatus();
      offCaption();
    };
  }, []);

  // 回到主界面时重读：设置里可能刚加了、删了借来的电脑。
  useEffect(() => {
    if (view === "main") VoxService.Borrowed().then((b) => setBorrowed(b.machines ?? []));
  }, [view]);
  // 正在说话时也立即生效；对方是不支持中途换的老版本时记下原因，显示在那一行。
  const [sendErr, setSendErr] = useState<Record<string, string>>({});
  const setSend = (id: string, on: boolean) =>
    VoxService.SetBorrowedSend(id, on)
      .then((b) => {
        setBorrowed(b.machines ?? []);
        setSendErr((e) => ({ ...e, [id]: "" }));
      })
      .catch((err) => {
        VoxService.Borrowed().then((b) => setBorrowed(b.machines ?? []));
        setSendErr((e) => ({ ...e, [id]: String(err?.message ?? err) }));
      });

  // 换了密钥、借来的电脑变了，可用的模型跟着变。
  const onModels = () => VoxService.Models().then((m) => setModels(m ?? []));
  const onKeys = (k: VendorKey[]) => {
    setKeys(k);
    onModels();
  };
  const names = makeNames(langs);
  const ready = usable(models).length > 0;

  const update = (patch: Partial<Settings>) =>
    setSettings((s) => {
      const n = { ...s, ...patch };
      saveSettings(n);
      return n;
    });

  const overlayOff = !overlay.support?.supported;
  const overlayOn = !!overlay.cfg?.enabled && !overlayOff;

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
            {keysSummary(keys)}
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
            model={settings.listenModel ?? ""}
            onModel={(listenModel) => update({ listenModel })}
            src={settings.listenSrc}
            dst={settings.listenDst}
            onLang={(listenSrc, listenDst) => update({ listenSrc, listenDst })}
            device={settings.program}
            onDevice={(program) => update({ program })}
            status={status[Kind.Listen]}
            board={boards.listen}
            onClear={() => setBoards((b) => ({ ...b, listen: emptyBoard() }))}
            keyReady={ready}
            audioOK={audio.ok}
            outputs={
              <>
                <Output label="耳机" hint="译音播到系统默认的输出设备" />
                <Output
                  label="悬浮字幕"
                  hint={overlayOff ? overlay.support?.reason || "当前桌面不支持" : "叠在所有窗口上面，包括全屏游戏和视频"}
                  checked={overlayOn}
                  disabled={overlayOff || !overlay.cfg}
                  onChange={(v) => overlay.cfg && overlay.change({ ...overlay.cfg, enabled: v })}
                  onSettings={() => setView("overlay")}
                />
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
            model={settings.speakModel ?? ""}
            onModel={(speakModel) => update({ speakModel })}
            src={settings.speakSrc}
            dst={settings.speakDst}
            onLang={(speakSrc, speakDst) => update({ speakSrc, speakDst })}
            device={settings.mic}
            onDevice={(mic) => update({ mic })}
            status={status[Kind.Speak]}
            board={boards.speak}
            onClear={() => setBoards((b) => ({ ...b, speak: emptyBoard() }))}
            keyReady={ready}
            audioOK={audio.ok}
            outputs={
              <>
                <Output label="Vox 虚拟麦克风" hint="在 Discord、游戏里把它选为输入设备，对方听到译后的声音" />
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
                {borrowed
                  .filter((m) => m.canDeliver)
                  .map((m) => {
                    // 说话时逐台显示送到没有：不论由哪台机器调模型，结果都报回本机。
                    const d = m.send && isActive(status[Kind.Speak]) ? status[Kind.Speak]?.deliver?.find((x) => x.node === m.id) : undefined;
                    const err = sendErr[m.id] || (d?.state === "failed" ? `没送到：${d.error || "原因不明"}` : "");
                    return (
                      <Output
                        key={m.id}
                        label={`${m.name} 的 Vox`}
                        hint={err || (d ? deliveryText(d.state) : "字推过去显示在对方那边；由哪台机器调模型按整条路的快慢自动定，说话中途勾选也立即生效")}
                        warn={!!err}
                        checked={m.send}
                        onChange={(v) => setSend(m.id, v)}
                        onSettings={() => setView("models")}
                      />
                    );
                  })}
                <Output
                  label="悬浮字幕"
                  hint={overlayOn ? "我说的也显示在悬浮字幕里" : "先在左边打开悬浮字幕"}
                  checked={!!overlay.cfg?.includeSpeak && overlayOn}
                  disabled={!overlayOn || !overlay.cfg}
                  onChange={(v) => overlay.cfg && overlay.change({ ...overlay.cfg, includeSpeak: v })}
                  onSettings={() => setView("overlay")}
                />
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
            <NavGroup>其它</NavGroup>
            <TabsTrigger value="hotkeys">热键</TabsTrigger>
            <TabsTrigger value="api">接口</TabsTrigger>
          </TabsList>
          <TabsContent value="models" className="min-h-0 overflow-y-auto">
            <ModelSettings keys={keys} models={models} names={names} onKeys={onKeys} onModels={onModels} />
          </TabsContent>
          <TabsContent value="overlay" className="min-h-0 overflow-y-auto">
            <OverlaySettings {...overlay} />
          </TabsContent>
          <TabsContent value="vrchat" className="min-h-0 overflow-y-auto">
            <VRChatSettings {...vrchat} />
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
type Section = "models" | "overlay" | "vrchat" | "hotkeys" | "api";
type View = "main" | Section;

function NavGroup({ children }: { children: ReactNode }) {
  return <div className="px-1.5 pt-3 pb-1 text-xs text-muted-foreground first:pt-0">{children}</div>;
}

// Output 是面板里「送到」的一行：这一路的结果去哪儿。没有开关的是一直送的（耳机、虚拟麦克风）。
// 常用的开关放在这里，细节（样式、地址、名单）点「设置」进对应一节。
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

// 悬浮字幕的状态放在 App 一级：启动时就要把保存的设置推给 Go（不管设置页有没有打开）。
// Go 校正样式后返回实际生效的设置；之后每改一项推一次并保存，悬浮窗实时跟着变。
function useOverlay(saved: SavedOverlay, onSaved: (c: SavedOverlay) => void) {
  const [support, setSupport] = useState<OverlaySupport | null>(null);
  const [cfg, setCfg] = useState<OverlayConfig | null>(null);
  const [error, setError] = useState("");

  const push = useCallback(
    (next: OverlayConfig) =>
      VoxService.SetOverlay(next)
        .then(setCfg)
        .catch((e) => setError(errMsg(e))),
    [],
  );

  useEffect(() => {
    VoxService.OverlaySupport().then(setSupport);
    // 没存过样式就传空样式，Go 换成默认样式。
    push({ enabled: saved.enabled, includeSpeak: saved.includeSpeak, style: saved.style ?? ({} as Style) });
  }, []);

  const change = (next: OverlayConfig) => {
    setError("");
    setCfg(next);
    onSaved(next);
    push(next);
  };

  // 全局热键「显示 / 隐藏悬浮字幕」：等同于在设置页拨开关。
  const latest = useRef({ cfg, support, change });
  latest.current = { cfg, support, change };
  useEffect(
    () =>
      onHotkey("toggle-overlay", () => {
        const { cfg, support, change } = latest.current;
        if (cfg && support?.supported) change({ ...cfg, enabled: !cfg.enabled });
      }),
    [],
  );
  return { support, cfg, error, change };
}

// onHotkey 订阅一个全局热键动作的按下，返回取消订阅函数。
function onHotkey(action: string, fn: () => void) {
  return Events.On(AppEvents.Hotkey, (ev) => {
    if (ev.data.action === action && ev.data.pressed) fn();
  });
}

// 全局热键：上次启用过就在启动时自动重新绑定。绑定要等桌面对话框，期间 busy。
function useHotkeys(saved: boolean, onSaved: (on: boolean) => void) {
  const [status, setStatus] = useState<HotkeyStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const enable = () => {
    setError("");
    setBusy(true);
    VoxService.EnableHotkeys()
      .then((st) => {
        setStatus(st);
        onSaved(true);
      })
      .catch((e) => {
        setError(errMsg(e));
        onSaved(false);
      })
      .finally(() => setBusy(false));
  };

  useEffect(() => {
    const off = Events.On(AppEvents.Hotkeys, (ev) => setStatus(ev.data));
    VoxService.HotkeyStatus().then((st) => {
      setStatus(st);
      if (saved && st.supported && !st.enabled) enable();
    });
    return off;
  }, []);

  const disable = () => {
    setError("");
    VoxService.DisableHotkeys().then(setStatus);
    onSaved(false);
  };
  const configure = () => {
    setError("");
    VoxService.ConfigureHotkeys().catch((e) => setError(errMsg(e)));
  };
  return { status, busy, error, enable, disable, configure };
}

// VRChat 聊天框输出：和悬浮字幕一样，启动时就把保存的设置推给 Go，之后每改一项推一次并保存。
// Go 补齐地址/端口后返回实际生效的设置；地址无效时返回错误，输出保持关闭。
function useVRChat(saved: VRChatConfig | undefined, onSaved: (c: VRChatConfig) => void) {
  const [cfg, setCfg] = useState<VRChatConfig | null>(null);
  const [error, setError] = useState("");

  const push = useCallback(
    (next: VRChatConfig) =>
      VoxService.SetVRChat(next)
        .then(setCfg)
        .catch((e) => {
          setCfg({ ...next, enabled: false });
          setError(errMsg(e));
        }),
    [],
  );

  useEffect(() => {
    if (saved) push(saved);
    else VoxService.DefaultVRChatConfig().then(push);
  }, []);

  const change = (next: VRChatConfig) => {
    setError("");
    setCfg(next);
    onSaved(next);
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
    }).catch((e) => setError(errMsg(e)));
  };

  // 全局热键「开始 / 停止」：和点按钮完全一样，缺条件时把原因显示在面板里。
  const latest = useRef({ active, start, p });
  latest.current = { active, start, p };
  useEffect(
    () =>
      onHotkey(`toggle-${p.kind}`, () => {
        const { active, start, p } = latest.current;
        if (active) VoxService.Stop(p.kind);
        else if (!p.keyReady) setError("请先在「设置 → 模型」里填写任意一家厂商的密钥");
        else if (p.kind === Kind.Listen && !p.device) setError("请先选择要抓的程序");
        else start();
      }),
    [p.kind],
  );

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
  const picked = chosen ?? autoPick(p.models, p.src, p.dst, p.names);
  const noModel = usable(p.models).length === 0 ? "未填写密钥" : "";
  const srcOptions = sourceUniverse(p.models, p.langs).map((c) => {
    const ok = candidates.some((m) => canSource(m.translate, c));
    const note = noModel || (ok ? "" : chosen ? `（${why(chosen.translate, c, p.dst, p.names)}）` : "（已填密钥的模型都不支持）");
    return { value: c, label: p.names(c), disabled: !!noModel || !ok, note: noModel ? "" : note };
  });
  const dstOptions = targetUniverse(p.models, p.langs).map((c) => {
    const ok = candidates.some((m) => canTarget(m.translate, c));
    const note = ok ? "" : chosen ? `（${chosen.title}不支持）` : "（已填密钥的模型都不支持）";
    return { value: c, label: p.names(c), disabled: !!noModel || !ok, note: noModel ? "" : note };
  });
  const AUTO_MODEL = "@auto"; // 下拉框不接受空字符串作值
  const modelOptions = [
    { value: AUTO_MODEL, label: "自动选择", note: picked && !chosen ? `（将用${picked.title}）` : "" },
    ...p.models.map((m) => {
      const reason = m.unavailable || why(m.translate, p.src, p.dst, p.names);
      return { value: m.name, label: m.title, disabled: !!reason, note: reason ? `（${reason}）` : "" };
    }),
  ];
  // 指定的模型或自动选中的模型做不到这对语种时，在按钮旁边说明。
  const pairProblem = noModel
    ? ""
    : chosen
      ? chosen.unavailable || why(chosen.translate, p.src, p.dst, p.names)
      : picked
        ? ""
        : `已填密钥的模型里，没有能把${p.names(p.src)}译成${p.names(p.dst)}的`;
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
            <span className="text-xs text-muted-foreground">{picked!.title}没有公布支持的语种列表，所选语种不保证能用</span>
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
                {r.from && <div className="text-xs font-medium text-muted-foreground">{r.from}</div>}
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
      {machine} · {route.path} {route.vendor}
    </span>
  );
}

function deliveryText(state: string) {
  switch (state) {
    case "connecting":
      return "正在连上对方…";
    case "sending":
      return "正在送，字显示在对方那边";
    case "done":
      return "这次说的已送到";
    default:
      return "";
  }
}
