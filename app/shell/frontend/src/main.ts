// 两套外壳（Wails、Electron）共用的界面。界面只认一个调用：call(方法名, 参数)，
// 方法由 Go 桌面核心（app/desktop 的 Core.Call）实现；"quit" 由外壳自己处理（退出整个 Vox）。
// 核心有变化时推事件过来（onEvent），界面不轮询：
//   - Electron：preload 挂上 window.voxElectron，经 IPC 转给 Go 子进程 voxdesktop；
//   - Wails：调进程内绑定的 Go 方法 main.Bridge.Call，事件名 "vox"（运行时脚本由 Wails 在 /wails/runtime.js 提供）。

interface CoreEvent {
  name: "dictation" | "changed" | "history";
  data: unknown;
}

interface Bridge {
  call(method: string, params?: unknown): Promise<unknown>;
  onEvent(cb: (ev: CoreEvent) => void): void;
}

interface Model {
  id: string;
  title?: string;
  api?: string;
  unavailable?: string;
}
interface Channel {
  id: string;
  name: string;
  driver: string;
  endpoint?: string;
  key: boolean;
  models: Model[];
}
interface Choice {
  id: string;
  title: string;
}
interface Protocol {
  driver: string;
  name: string;
  endpoint: string;
  keyEnv?: string;
  apis?: Choice[];
  models?: Choice[];
}
interface TranscribeModel {
  profile: string;
  label: string;
  languages?: string[];
  autoLanguage: boolean;
  anyLanguage?: boolean;
  realtime?: boolean;
  unavailable?: string;
}
interface Result {
  at: string;
  ok: boolean;
  text?: string;
  message: string;
  warning?: boolean;
  entryId?: string;
  canRetry?: boolean;
}
interface Dictation {
  state: "idle" | "recording" | "transcribing";
  source?: string;
  since?: string;
  level: number;
  pending: number;
  live?: boolean;
  preview?: string;
  last?: Result;
  retryable?: boolean;
}
interface Settings {
  model: string;
  language?: string;
  output: "paste" | "clipboard" | "history";
  stripPunctuation: boolean;
  sentenceBreak: boolean;
  hotkey: boolean;
  hotkeyMode: "hold" | "toggle";
  microphone?: string;
  historyLimit?: number;
  keepAudio?: boolean;
  streaming: boolean;
  cleanAudio: boolean;
  maxSeconds: number;
  silenceStopMs?: number;
}
interface Check {
  name: string;
  status: "ok" | "warn" | "error";
  detail: string;
  hint?: string;
}
interface Diagnosis {
  checks: Check[];
  model?: string;
  target?: string;
}
interface ModelTest {
  ok: boolean;
  model: string;
  latencyMs: number;
  text?: string;
  message: string;
}
interface Microphone {
  id: string;
  name: string;
  default: boolean;
}
interface Hotkey {
  supported: boolean;
  reason?: string;
  checking: boolean;
  active: boolean;
  binding: boolean;
  trigger?: string;
  canConfigure: boolean;
  error?: string;
}
interface State {
  shell: string;
  pid: number;
  started: string;
  tray: boolean;
  autostart: { enabled: boolean; shell?: string; exec?: string; error?: string };
  channels: { dir: string; fresh: boolean; error?: string; list: Channel[] };
  protocols: Protocol[];
  models: TranscribeModel[];
  settings: Settings;
  settingsError?: string;
  hotkey: Hotkey;
  output: { session: string; clipboard: string[]; paste: string[]; hint?: string };
  dictation: Dictation;
  historyPath: string;
  keptAudio?: { at: string; durationMs: number };
  keptAudioDir: string;
}
interface HistoryEntry {
  id: string;
  time: string;
  durationMs: number;
  latencyMs: number;
  model: string;
  text: string;
  error?: string;
  delivery?: string;
  retry?: boolean;
}
interface HistoryPage {
  entries: HistoryEntry[];
  total: number;
  all: number;
  broken: number;
  error?: string;
}

const shellNames: Record<string, string> = { wails: "Wails", electron: "Electron" };
const langNames: Record<string, string> = {
  zh: "中文", en: "英语", yue: "粤语", ja: "日语", ko: "韩语", fr: "法语", de: "德语", es: "西班牙语", ru: "俄语",
  it: "意大利语", pt: "葡萄牙语", ar: "阿拉伯语",
};

async function connect(): Promise<Bridge> {
  const electron = (window as unknown as { voxElectron?: Bridge }).voxElectron;
  if (electron) return electron;
  const url = "/wails/runtime.js"; // 写成变量，TypeScript 不去解析这个运行时才有的模块
  const rt = await import(url);
  return {
    call: (method, params) => rt.Call.ByName("main.Bridge.Call", method, params ?? {}),
    onEvent: (cb) => rt.Events.On("vox", (ev: { data: CoreEvent }) => cb(ev.data)),
  };
}

// ---- 小工具 ----
const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;

function el<K extends keyof HTMLElementTagNameMap>(tag: K, props: Partial<HTMLElementTagNameMap[K]> = {}, ...children: (Node | string)[]) {
  const e = document.createElement(tag);
  Object.assign(e, props);
  e.append(...children);
  return e;
}

function message(e: unknown) {
  return e instanceof Error ? e.message : String(e);
}

function showError(e: unknown) {
  const box = $("error");
  box.textContent = message(e);
  box.hidden = false;
}
function clearError() {
  $("error").hidden = true;
}

let toastTimer = 0;
function toast(text: string, error = false) {
  const t = $("toast");
  t.textContent = text;
  t.className = error ? "toast error" : "toast";
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = window.setTimeout(() => (t.hidden = true), error ? 5000 : 1800);
}

function fmtTime(iso: string) {
  const d = new Date(iso);
  const today = new Date();
  const time = d.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
  return d.toDateString() === today.toDateString() ? time : `${d.toLocaleDateString("zh-CN")} ${time}`;
}
const secs = (ms: number) => (ms / 1000).toFixed(1) + " 秒";

// ---- 全局 ----
let bridge: Bridge;
let state: State | undefined;

async function call<T = State>(method: string, params?: unknown): Promise<T> {
  return (await bridge.call(method, params)) as T;
}

/** 调一个改设置的方法：成功时用返回的新状态重画并提示「已保存」，失败时提示原因并重画回真实状态。 */
async function change(method: string, params: unknown, saved = "已保存") {
  try {
    const s = await call(method, params);
    if (s) render(s);
    clearError();
    if (saved) toast(saved);
    return true;
  } catch (e) {
    toast(message(e), true);
    await refresh();
    return false;
  }
}

async function refresh() {
  try {
    render(await call("state"));
    clearError();
  } catch (e) {
    showError(e);
  }
}

// ---- 页签（方向键在页签之间移动，Tab 进入页面内容） ----
const tabs = ["dictate", "history", "models", "app"];
function selectTab(name: string, focus = false) {
  for (const t of tabs) {
    const b = $(`tab-${t}`);
    const on = t === name;
    b.setAttribute("aria-selected", String(on));
    b.tabIndex = on ? 0 : -1;
    $(`panel-${t}`).hidden = !on;
    if (on && focus) b.focus();
  }
  if (name === "history") void loadHistory();
}
function setupTabs() {
  for (const t of tabs) $(`tab-${t}`).addEventListener("click", () => selectTab(t));
  $("tabs").addEventListener("keydown", (e) => {
    const cur = tabs.findIndex((t) => $(`tab-${t}`).getAttribute("aria-selected") === "true");
    const keys: Record<string, number> = { ArrowRight: cur + 1, ArrowLeft: cur - 1, Home: 0, End: tabs.length - 1 };
    const next = keys[e.key];
    if (next === undefined) return;
    e.preventDefault();
    selectTab(tabs[(next + tabs.length) % tabs.length], true);
  });
}

// ---- 语音输入：状态 ----
let dictation: Dictation | undefined;
let clock = 0;

function renderDictation(d: Dictation) {
  dictation = d;
  const status = $("status");
  const text = $("status-text");
  const rec = $<HTMLButtonElement>("rec");
  const recNote = $("rec-note");
  const recording = d.state === "recording";
  status.className = "status " + d.state;
  $("meter").hidden = !recording;
  $("meter-bar").style.width = Math.min(100, Math.round(Math.sqrt(d.level) * 100)) + "%";
  clearInterval(clock);
  if (recording) {
    const tick = () => {
      const s = Math.max(0, (Date.now() - new Date(d.since!).getTime()) / 1000);
      text.textContent = `正在录音 ${Math.floor(s / 60)}:${String(Math.floor(s % 60)).padStart(2, "0")}`;
    };
    tick();
    clock = window.setInterval(tick, 500);
    rec.textContent = "结束并识别";
    rec.classList.add("recording");
    recNote.textContent =
      d.source === "hotkey"
        ? state?.settings.hotkeyMode === "toggle" ? "热键开始的录音：再按一次热键结束" : "热键开始的录音：松开热键结束"
        : d.source === "tray" ? "托盘开始的录音：在托盘菜单或这里结束" : "说完点「结束并识别」";
  } else {
    rec.textContent = "开始录音";
    rec.classList.remove("recording");
    if (d.state === "transcribing") {
      text.textContent = d.pending > 1 ? `正在识别（还有 ${d.pending - 1} 段排队）` : "正在识别…";
      recNote.textContent = "识别中也可以接着说下一段";
    } else if (d.last && !d.last.ok) {
      status.className = "status failed";
      text.textContent = "上一段失败";
      recNote.textContent = "";
    } else {
      if (d.last) status.className = "status done";
      text.textContent = "就绪";
      recNote.textContent = "";
    }
  }
  $("rec-cancel").hidden = d.state === "idle";
  $("preview-box").hidden = !d.preview;
  $("preview").textContent = d.preview ?? "";

  const last = d.last;
  const haveAudio = !!state?.settings.keepAudio && !!state.keptAudio;
  $<HTMLButtonElement>("retry").disabled = !haveAudio || d.state !== "idle";
  $("last").hidden = !last;
  if (last) {
    const msg = $("last-message");
    msg.textContent = `${fmtTime(last.at)}  ${last.message}`;
    msg.className = "note " + (!last.ok ? "error" : last.warning ? "warn" : "ok");
    $("last-text").textContent = last.text ?? "";
    $("last-text").hidden = !last.text;
    $("last-copy").hidden = !last.entryId || !last.text;
    $("last-retry").hidden = !last.canRetry || !haveAudio || d.state !== "idle";
  }
}

// ---- 保留录音（缺省关，隐私说明写在开关下面） ----
function renderKeep(st: State) {
  const on = !!st.settings.keepAudio;
  const box = $<HTMLInputElement>("keep-audio");
  box.checked = on;
  box.disabled = !!st.settingsError;
  const k = st.keptAudio;
  let text = `缺省关闭。打开后，每段送去识别的录音以 WAV 存在本机 ${st.keptAudioDir}（只留最近一段，只有你的账户能读），` +
    "重新识别时只发给当时选的识别服务；关掉开关或点「清除」立刻删除。";
  if (on) text += k ? ` 现在保留着 ${fmtTime(k.at)} 的一段（${secs(k.durationMs)}）。` : " 现在还没有保留的录音。";
  else if (k) text += ` 还有一段 ${fmtTime(k.at)} 的录音没删，可以点「清除」。`;
  $("keep-note").textContent = text;
  $<HTMLButtonElement>("keep-clear").disabled = !k;
  if (dictation) renderDictation(dictation);
}

async function retry() {
  try {
    renderDictation(await call<Dictation>("retry", {}));
    toast(state?.settings.output === "history" ? "开始重新识别，结果只记进历史" : "开始重新识别，结果只复制到剪贴板");
  } catch (e) {
    toast(message(e), true);
  }
}

// ---- 语音输入：热键与设置 ----
function renderHotkey(h: Hotkey, s: Settings) {
  const box = $<HTMLInputElement>("hotkey");
  const note = $("hotkey-note");
  box.checked = h.active || h.binding;
  box.disabled = h.checking || !h.supported;
  $("hotkey-actions").hidden = !(h.active && h.canConfigure);
  note.className = "note";
  if (h.checking) note.textContent = "正在检查桌面是否支持全局热键…";
  else if (!h.supported) {
    note.textContent = (h.reason || "当前桌面不支持全局热键") + "。可以用下面的「开始录音」按钮。";
    note.className = "note warn";
  } else if (h.binding) note.textContent = "正在等桌面的对话框：请在弹出的窗口里选一个按键并确认。取消勾选可以放弃。";
  else if (h.active) {
    note.textContent = h.trigger
      ? s.hotkeyMode === "toggle"
        ? `按一下 ${h.trigger} 开始说话，再按一下结束并识别。`
        : `按住 ${h.trigger} 说话，松开识别。桌面不发「松开」时，再按一次结束。`
      : "已启用，但桌面还没给这个动作分配按键：" + (h.canConfigure ? "点「更改按键」去设置。" : "请到系统设置的快捷键里给「Vox 语音输入」设一个。");
    if (!h.trigger) note.className = "note warn";
  } else if (h.error) {
    note.textContent = h.error;
    note.className = "note error";
  } else note.textContent = s.hotkey ? "正在重新绑定…" : "启用后桌面会弹出对话框，让你选按键。";
  $<HTMLSelectElement>("hotkey-mode").value = s.hotkeyMode;
}

// ---- 麦克风：列表要连音频服务，不放进 state，打开页面、窗口拿到焦点时单独取 ----
let mics: { list: Microphone[]; error?: string } = { list: [] };
async function loadMicrophones() {
  try {
    mics = await call<{ list: Microphone[]; error?: string }>("microphones");
  } catch (e) {
    mics = { list: [], error: message(e) };
  }
  if (state) renderMicrophones(state);
}

function renderMicrophones(st: State) {
  const sel = $<HTMLSelectElement>("microphone");
  if (document.activeElement === sel) return; // 正在选，别打断
  const cur = st.settings.microphone ?? "";
  const def = mics.list.find((m) => m.default);
  const opts = [el("option", { value: "", textContent: "系统默认" + (def ? `（现在是 ${def.name}）` : "") })];
  for (const m of mics.list) opts.push(el("option", { value: m.id, textContent: m.name }));
  const missing = cur !== "" && !mics.list.some((m) => m.id === cur);
  if (missing) opts.push(el("option", { value: cur, textContent: `${cur}（现在不可用）` }));
  sel.replaceChildren(...opts);
  sel.value = cur;
  sel.disabled = !!st.settingsError;
  const note = $("microphone-note");
  note.className = "note warn";
  if (missing && !mics.error) note.textContent = "选的麦克风现在不在（拔掉了或改了名），录音会报错：请换一个或改回系统默认。";
  else if (mics.error) note.textContent = "列不出麦克风：" + mics.error;
  else note.textContent = "";
}

let modelsKey = "";
function renderSettings(st: State) {
  const s = st.settings;
  const err = $("settings-error");
  err.textContent = st.settingsError ?? "";
  err.hidden = !st.settingsError;
  for (const id of ["model", "language", "language-code", "output", "strip", "sentence", "hotkey-mode", "clean-audio", "max-seconds", "silence-stop"]) {
    ($(id) as HTMLInputElement).disabled = !!st.settingsError;
  }

  // 模型列表变了才重建选项，免得打断正在操作的下拉框。
  const sel = $<HTMLSelectElement>("model");
  const key = JSON.stringify([st.models, s.model]);
  if (key !== modelsKey) {
    modelsKey = key;
    const opts: HTMLOptionElement[] = [el("option", { value: "", textContent: st.models.length ? "（请选择）" : "（没有可用的识别模型）" })];
    for (const m of st.models) {
      opts.push(el("option", { value: m.profile, textContent: m.label + (m.realtime ? "（实时）" : "") + (m.unavailable ? `（${m.unavailable}）` : "") }));
    }
    if (s.model && !st.models.some((m) => m.profile === s.model)) {
      opts.push(el("option", { value: s.model, textContent: `${s.model}（已不在）` }));
    }
    sel.replaceChildren(...opts);
  }
  sel.value = s.model;
  const cur = st.models.find((m) => m.profile === s.model);
  const note = $("model-note");
  note.className = "note";
  if (!st.models.length) note.textContent = "渠道里还没有能做语音识别的模型：到「模型」页给渠道填密钥，或添加识别模型（如 qwen-audio-3.1-asr-flash）。";
  else if (!s.model) note.textContent = "选一个识别模型后才能开始语音输入。";
  else if (!cur) (note.textContent = "这个模型所在的渠道或模型已被删除，请重新选。"), (note.className = "note error");
  else if (cur.unavailable) (note.textContent = `现在用不了：${cur.unavailable}。到「模型」页处理。`), (note.className = "note warn");
  else note.textContent = "";

  // 语种：模型给了语种表就选，只能传代码的就填。
  const lang = $<HTMLSelectElement>("language");
  const code = $<HTMLInputElement>("language-code");
  const langs = cur?.languages ?? [];
  const choices: HTMLOptionElement[] = [];
  if (!cur || cur.autoLanguage) choices.push(el("option", { value: "", textContent: "自动识别" }));
  for (const l of langs) choices.push(el("option", { value: l, textContent: langNames[l] ? `${langNames[l]}（${l}）` : l }));
  if (s.language && !langs.includes(s.language) && !cur?.anyLanguage) {
    choices.push(el("option", { value: s.language, textContent: `${s.language}（这个模型不支持）` }));
  }
  const freeText = !!cur?.anyLanguage && !langs.length;
  lang.hidden = freeText;
  code.hidden = !freeText;
  if (freeText) {
    if (document.activeElement !== code) code.value = s.language ?? "";
  } else if (document.activeElement !== lang) {
    lang.replaceChildren(...choices);
    lang.value = s.language ?? "";
  }

  $<HTMLSelectElement>("output").value = s.output;
  const out = $("output-note");
  const hint = st.output.hint ?? "";
  out.textContent = s.output === "history" ? "" : hint;
  out.className = "note warn";
  if (!out.textContent && s.output === "paste" && st.output.paste.length) {
    out.textContent = `用 ${st.output.paste[0]} 模拟 Ctrl+V，文字粘到松开热键后拿焦点的窗口；粘不上时留在剪贴板。`;
    out.className = "note";
  }
  renderMicrophones(st);
  $<HTMLInputElement>("strip").checked = s.stripPunctuation;
  const sentence = $<HTMLInputElement>("sentence");
  sentence.checked = s.sentenceBreak;
  sentence.disabled = !!st.settingsError || !s.stripPunctuation;
  const streaming = $<HTMLInputElement>("streaming");
  streaming.checked = s.streaming;
  streaming.disabled = !!st.settingsError;
  $("streaming-note").textContent = !cur
    ? ""
    : cur.realtime
      ? s.streaming ? "录音时会把声音发送给识别服务。实时连接中断或缺少定稿时会重发整段录音，已发送的部分可能重复计费。" : "已关闭实时识别。录音结束后整段发送。"
      : "这个模型只能整段识别：松开后才出字。";
  $<HTMLInputElement>("clean-audio").checked = s.cleanAudio;
  $("clean-audio-note").textContent = s.cleanAudio
    ? "整段识别前把太轻的声音调大、太响的压住，裁掉开头结尾的长静音（前后各留 0.2 秒）。边说边出字送的是原始录音。"
    : "整段识别送的就是录下的原始录音。";
  selectValue("max-seconds", s.maxSeconds, (v) => `${v} 秒`);
  selectValue("silence-stop", s.silenceStopMs ?? 0, (v) => `静音 ${v / 1000} 秒自动结束`);
}

/** 选中 value；设置文件里是下拉框没有的值时补一项，不悄悄改成别的。 */
function selectValue(id: string, value: number, label: (v: number) => string) {
  const sel = $<HTMLSelectElement>(id);
  const v = String(value);
  if (!Array.from(sel.options).some((o) => o.value === v)) sel.append(el("option", { value: v, textContent: label(value) }));
  sel.value = v;
}

function setupDictate() {
  const box = $<HTMLInputElement>("hotkey");
  box.addEventListener("change", async () => {
    const enabled = box.checked;
    if (!enabled) {
      await change("setHotkey", { enabled }, "全局热键已停用");
      return;
    }
    box.disabled = true;
    // 启用要等桌面的对话框，可能很久；期间界面靠 changed 事件显示「正在等」。
    await change("setHotkey", { enabled }, "全局热键已启用");
  });
  $("hotkey-configure").addEventListener("click", () => change("configureHotkey", {}, ""));
  $("rec").addEventListener("click", async () => {
    try {
      renderDictation(await call<Dictation>("record", { action: dictation?.state === "recording" ? "stop" : "start" }));
    } catch (e) {
      toast(message(e), true);
    }
  });
  $("rec-cancel").addEventListener("click", async () => {
    try {
      renderDictation(await call<Dictation>("record", { action: "cancel" }));
    } catch (e) {
      toast(message(e), true);
    }
  });
  $("last-copy").addEventListener("click", () => copyEntry(dictation?.last?.entryId));
  $("last-retry").addEventListener("click", retry);
  $("retry").addEventListener("click", retry);
  $("keep-audio").addEventListener("change", () => {
    const on = $<HTMLInputElement>("keep-audio").checked;
    void change("updateSettings", { keepAudio: on }, on ? "之后的录音会保留最近一段" : "已关闭，保留的录音已删除");
  });
  $("keep-clear").addEventListener("click", () => change("clearKeptAudio", {}, "保留的录音已删除"));
  $("model").addEventListener("change", () => {
    const model = $<HTMLSelectElement>("model").value;
    const m = state?.models.find((x) => x.profile === model);
    const params: Record<string, unknown> = { model };
    // 换模型时，新模型不支持当前语种就退回自动识别（或它支持的第一个）。
    const lang = state?.settings.language ?? "";
    if (m && !(lang === "" ? m.autoLanguage : m.anyLanguage || m.languages?.includes(lang))) {
      params.language = m.autoLanguage ? "" : (m.languages?.[0] ?? "");
    }
    void change("updateSettings", params);
  });
  $("language").addEventListener("change", () => change("updateSettings", { language: $<HTMLSelectElement>("language").value }));
  $("language-code").addEventListener("change", () => change("updateSettings", { language: $<HTMLInputElement>("language-code").value.trim() }));
  $("output").addEventListener("change", () => change("updateSettings", { output: $<HTMLSelectElement>("output").value }));
  $("hotkey-mode").addEventListener("change", () => change("updateSettings", { hotkeyMode: $<HTMLSelectElement>("hotkey-mode").value }));
  const mic = $<HTMLSelectElement>("microphone");
  mic.addEventListener("change", async () => {
    await change("updateSettings", { microphone: mic.value });
    mic.blur();
    await loadMicrophones();
  });
  $("strip").addEventListener("change", () => change("updateSettings", { stripPunctuation: $<HTMLInputElement>("strip").checked }));
  $("sentence").addEventListener("change", () => change("updateSettings", { sentenceBreak: $<HTMLInputElement>("sentence").checked }));
  $("streaming").addEventListener("change", () => change("updateSettings", { streaming: $<HTMLInputElement>("streaming").checked }));
  $("clean-audio").addEventListener("change", () => change("updateSettings", { cleanAudio: $<HTMLInputElement>("clean-audio").checked }));
  $("max-seconds").addEventListener("change", () => change("updateSettings", { maxSeconds: Number($<HTMLSelectElement>("max-seconds").value) }));
  $("silence-stop").addEventListener("change", () => change("updateSettings", { silenceStopMs: Number($<HTMLSelectElement>("silence-stop").value) }));
}

async function copyEntry(id?: string) {
  if (!id) return;
  try {
    await call("copyHistory", { id });
    toast("已复制到剪贴板");
  } catch (e) {
    toast(message(e), true);
  }
}

// ---- 历史 ----
const historyLimit = 200;
const expanded = new Set<string>();
let clearArmed = 0;

async function loadHistory() {
  let page: HistoryPage;
  try {
    page = await call<HistoryPage>("history", { query: $<HTMLInputElement>("history-query").value, limit: historyLimit });
  } catch (e) {
    showError(e);
    return;
  }
  const note = $("history-note");
  const q = $<HTMLInputElement>("history-query").value.trim();
  const parts: string[] = [];
  if (page.error) parts.push("历史读不出来：" + page.error);
  else if (q) parts.push(`找到 ${page.total} 条（共 ${page.all} 条）`);
  else if (page.all) parts.push(`共 ${page.all} 条`);
  if (page.total > page.entries.length) parts.push(`只显示最近 ${page.entries.length} 条，更早的用搜索找`);
  if (page.broken) parts.push(`${page.broken} 行读不懂，原样留在文件里`);
  note.textContent = parts.join("；");
  note.className = page.error ? "note error" : "note";
  $<HTMLButtonElement>("history-clear").disabled = !page.all && !page.broken;

  const list = $("history");
  if (!page.entries.length) {
    list.replaceChildren(
      el("li", { className: "empty" }, page.error ? "" : q ? "没有符合的记录" : "还没有语音输入记录。按住热键说一句，或在「语音输入」页点「开始录音」。"),
    );
    return;
  }
  list.replaceChildren(...page.entries.map(historyItem));
}

function historyItem(e: HistoryEntry) {
  const meta = el("div", { className: "meta" },
    el("span", { textContent: fmtTime(e.time) }),
    el("span", { textContent: `${secs(e.durationMs)} → ${secs(e.latencyMs)}`, title: "录音时长 → 识别用时" }),
    el("span", { textContent: e.model }),
    el("span", { className: "grow" }),
  );
  const body: Node[] = [meta];
  if (e.text) {
    const long = e.text.length > 140 || e.text.split("\n").length > 3;
    const text = el("div", { className: "text" + (long && !expanded.has(e.id) ? " clamp" : ""), textContent: e.text });
    body.push(text);
    if (long) {
      const more = el("button", { type: "button", className: "small", textContent: expanded.has(e.id) ? "收起" : "展开" });
      more.addEventListener("click", () => {
        if (expanded.has(e.id)) expanded.delete(e.id);
        else expanded.add(e.id);
        text.classList.toggle("clamp", !expanded.has(e.id));
        more.textContent = expanded.has(e.id) ? "收起" : "展开";
      });
      meta.append(more);
    }
    const copy = el("button", { type: "button", className: "small", textContent: "复制" });
    copy.addEventListener("click", () => copyEntry(e.id));
    meta.append(copy);
  }
  if (e.error) body.push(el("p", { className: "error", textContent: "识别失败：" + e.error }));
  else if (e.delivery) body.push(el("p", { className: "note", textContent: e.delivery }));
  if (e.retry && e.error) body.push(el("p", { className: "note", textContent: "（重新识别）" }));
  const del = el("button", { type: "button", className: "small danger", textContent: "删除" });
  del.addEventListener("click", async () => {
    try {
      await call("deleteHistory", { id: e.id });
      toast("已删除");
      await loadHistory();
    } catch (err) {
      toast(message(err), true);
    }
  });
  meta.append(del);
  return el("li", {}, ...body);
}

function renderHistoryLimit(st: State) {
  const sel = $<HTMLSelectElement>("history-limit");
  const v = String(st.settings.historyLimit ?? 0);
  if (!Array.from(sel.options).some((o) => o.value === v)) sel.append(el("option", { value: v, textContent: `${v} 条` }));
  sel.value = v;
  sel.disabled = !!st.settingsError;
}

function setupHistory() {
  $("history-limit").addEventListener("change", async () => {
    const limit = Number($<HTMLSelectElement>("history-limit").value);
    await change("updateSettings", { historyLimit: limit }, limit ? `只留最新的 ${limit} 条` : "历史不限条数");
    await loadHistory();
  });
  let timer = 0;
  $("history-query").addEventListener("input", () => {
    clearTimeout(timer);
    timer = window.setTimeout(loadHistory, 150);
  });
  const btn = $<HTMLButtonElement>("history-clear");
  btn.addEventListener("click", async () => {
    if (!clearArmed) {
      btn.textContent = "确认清空全部？";
      btn.classList.add("danger");
      clearArmed = window.setTimeout(() => {
        clearArmed = 0;
        btn.textContent = "清空";
        btn.classList.remove("danger");
      }, 4000);
      return;
    }
    clearTimeout(clearArmed);
    clearArmed = 0;
    btn.textContent = "清空";
    btn.classList.remove("danger");
    try {
      await call("clearHistory");
      toast("历史已清空");
    } catch (e) {
      toast(message(e), true);
    }
    await loadHistory();
  });
}

// ---- 模型（渠道） ----
let editing: Channel | null = null; // null = 编辑器关着；id 为空 = 新建

function protocol(driver: string) {
  return state?.protocols.find((p) => p.driver === driver);
}

function renderChannels(st: State) {
  const ch = st.channels;
  const note = $("channels-note");
  note.className = ch.error ? "note error" : "note";
  note.textContent = ch.error
    ? `配置读不出来，Vox 不会改动它：${ch.error}`
    : (ch.fresh ? "还没有保存过渠道，下面是内置默认（改动后才写文件）。" : "") + `配置目录 ${ch.dir}`;
  $<HTMLButtonElement>("channel-new").disabled = !!ch.error;
  const list = $("channels");
  if (!ch.list.length) {
    list.replaceChildren(el("li", { className: "empty" }, ch.error ? "" : "还没有渠道。点「新建渠道」添加一个。"));
  } else {
    list.replaceChildren(
      ...ch.list.map((c) => {
        const p = protocol(c.driver);
        const broken = c.models.filter((m) => m.unavailable);
        const edit = el("button", { type: "button", className: "small", textContent: "编辑", disabled: !!ch.error });
        edit.addEventListener("click", () => openEditor(c));
        return el("li", {},
          el("div", { className: "meta" },
            el("span", { className: "title", textContent: c.name }),
            el("span", { className: "badge" + (c.key ? " ok" : ""), textContent: c.key ? "已填密钥" : "未填密钥" }),
            el("span", { className: "grow" }),
            edit,
          ),
          el("div", { className: "meta" },
            el("span", { textContent: p?.name ?? c.driver }),
            el("span", { textContent: c.endpoint || "官方地址" }),
            el("span", { textContent: `${c.models.length} 个模型` + (broken.length ? `，${broken.length} 个用不了（${broken[0].unavailable}）` : "") }),
          ),
        );
      }),
    );
  }
  // 编辑中的渠道被删掉了（比如别处改了配置）：关掉编辑器。
  if (editing?.id && !ch.list.some((c) => c.id === editing!.id)) closeEditor();
  if (editing?.id) renderKeyState(ch.list.find((c) => c.id === editing!.id)!);
}

function renderKeyState(c: Channel) {
  const p = protocol(c.driver);
  let text = c.key ? "已填写密钥（不显示原文）。" : "还没有填写密钥。";
  if (!c.key && p?.keyEnv && !c.endpoint) text += `地址留空时会退回读环境变量 ${p.keyEnv}。`;
  if (!c.key && c.endpoint) text += "自定义地址的本机服务可以不填。";
  $("ed-key-state").textContent = text;
  $<HTMLButtonElement>("ed-key-clear").disabled = !c.key;
}

function modelRow(m: Model, apis: Choice[]) {
  const id = el("input", { type: "text", value: m.id, placeholder: "模型名（厂商的写法）", required: true });
  id.setAttribute("list", "ed-known");
  id.dataset.field = "id";
  const title = el("input", { type: "text", value: m.title ?? "", placeholder: "显示名（可空）" });
  title.dataset.field = "title";
  const remove = el("button", { type: "button", className: "small", textContent: "移除" });
  const li = el("li", { className: apis.length ? "" : "noapi" }, id, title);
  if (apis.length) {
    const api = el("select", {}, el("option", { value: "", textContent: "按模型名判断" }), ...apis.map((a) => el("option", { value: a.id, textContent: a.title })));
    api.value = m.api ?? "";
    api.dataset.field = "api";
    li.append(api);
  }
  if (m.unavailable) li.title = "用不了：" + m.unavailable;
  li.append(remove);
  remove.addEventListener("click", () => li.remove());
  return li;
}

function fillModels(driver: string, models: Model[]) {
  const p = protocol(driver);
  const apis = p?.apis ?? [];
  $("ed-models").replaceChildren(...models.map((m) => modelRow(m, apis)));
  $("ed-known").replaceChildren(...(p?.models ?? []).map((m) => el("option", { value: m.id, textContent: m.title })));
}

function openEditor(c: Channel | null) {
  const st = state!;
  const isNew = !c;
  const driver = c?.driver ?? st.protocols[0]?.driver ?? "";
  editing = c ?? { id: "", name: "", driver, key: false, models: [] };
  $("editor-title").textContent = isNew ? "新建渠道" : `编辑「${c!.name}」`;
  const drv = $<HTMLSelectElement>("ed-driver");
  drv.replaceChildren(...st.protocols.map((p) => el("option", { value: p.driver, textContent: `${p.name}（${p.driver}）` })));
  drv.value = driver;
  drv.disabled = !isNew;
  $("ed-driver-note").textContent = isNew ? "建好后不能换协议。" : "";
  const p = protocol(driver);
  $<HTMLInputElement>("ed-name").value = c?.name ?? p?.name ?? "";
  $<HTMLInputElement>("ed-endpoint").value = c?.endpoint ?? "";
  $<HTMLInputElement>("ed-endpoint").placeholder = `留空 = 官方地址 ${p?.endpoint ?? ""}`;
  fillModels(driver, c?.models ?? (p?.models ?? []).map((m) => ({ id: m.id, title: m.title })));
  $("ed-delete").hidden = isNew;
  $("ed-delete").dataset.armed = "";
  $("ed-delete").textContent = "删除渠道";
  $<HTMLInputElement>("ed-key").value = "";
  $("ed-key-save").hidden = isNew;
  $("ed-key-clear").hidden = isNew;
  if (isNew) $("ed-key-state").textContent = "可以现在填，也可以保存后再填。";
  else renderKeyState(c!);
  $("editor").hidden = false;
  $("ed-name").focus();
}

function closeEditor() {
  editing = null;
  $("editor").hidden = true;
  $<HTMLInputElement>("ed-key").value = "";
}

function editorChannel() {
  const models: Model[] = [];
  for (const li of Array.from($("ed-models").children)) {
    const get = (f: string) => (li.querySelector(`[data-field="${f}"]`) as HTMLInputElement | null)?.value.trim() ?? "";
    const m: Model = { id: get("id"), title: get("title") };
    const api = get("api");
    if (api) m.api = api;
    if (!m.title) delete m.title;
    models.push(m);
  }
  return {
    id: editing!.id,
    name: $<HTMLInputElement>("ed-name").value.trim(),
    driver: $<HTMLSelectElement>("ed-driver").value,
    endpoint: $<HTMLInputElement>("ed-endpoint").value.trim(),
    models,
  };
}

function setupModels() {
  $("channel-new").addEventListener("click", () => openEditor(null));
  $("ed-cancel").addEventListener("click", closeEditor);
  $("ed-driver").addEventListener("change", () => {
    const driver = $<HTMLSelectElement>("ed-driver").value;
    const p = protocol(driver);
    $<HTMLInputElement>("ed-name").value = p?.name ?? "";
    $<HTMLInputElement>("ed-endpoint").placeholder = `留空 = 官方地址 ${p?.endpoint ?? ""}`;
    fillModels(driver, (p?.models ?? []).map((m) => ({ id: m.id, title: m.title })));
  });
  $("ed-add-model").addEventListener("click", () => {
    const p = protocol($<HTMLSelectElement>("ed-driver").value);
    const row = modelRow({ id: "" }, p?.apis ?? []);
    $("ed-models").append(row);
    (row.querySelector("input") as HTMLInputElement).focus();
  });
  $("editor").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const draft = editing;
    const ch = editorChannel();
    const key = $<HTMLInputElement>("ed-key").value.trim();
    try {
      const res = await call<{ id: string; state: State }>("saveChannel", { channel: ch });
      render(res.state);
      if (key) {
        try {
          render(await call("setKey", { id: res.id, key }));
        } catch (err) {
          // 渠道已写入。重试应当修改它，不能再新增一个同名渠道。
          const saved = res.state.channels.list.find((c) => c.id === res.id);
          if (editing === draft && saved && !ch.id) {
            openEditor(saved);
            $<HTMLInputElement>("ed-key").value = key;
          }
          toast("渠道已保存，密钥未保存：" + message(err), true);
          return;
        }
      }
      toast(ch.id ? "渠道已保存" : "渠道已添加");
      if (editing === draft) closeEditor();
    } catch (e) {
      toast(message(e), true);
    }
  });
  $("ed-delete").addEventListener("click", async () => {
    const btn = $<HTMLButtonElement>("ed-delete");
    if (btn.dataset.armed !== "1") {
      btn.dataset.armed = "1";
      btn.textContent = "确认删除？（密钥一起删）";
      setTimeout(() => {
        btn.dataset.armed = "";
        btn.textContent = "删除渠道";
      }, 4000);
      return;
    }
    btn.dataset.armed = "";
    btn.textContent = "删除渠道";
    if (await change("deleteChannel", { id: editing!.id }, "渠道已删除")) closeEditor();
  });
  $("ed-key-save").addEventListener("click", async () => {
    const input = $<HTMLInputElement>("ed-key");
    const key = input.value.trim();
    if (!key) {
      toast("先填写密钥", true);
      return;
    }
    if (await change("setKey", { id: editing!.id, key }, "密钥已保存")) input.value = "";
  });
  $("ed-key-clear").addEventListener("click", async () => {
    const draft = editing!;
    if (await change("clearKey", { id: draft.id }, "密钥已清除") && editing === draft) {
      $<HTMLInputElement>("ed-key").value = "";
    }
  });
}

// ---- 常驻 ----
function renderApp(s: State) {
  $("tray").textContent = s.tray ? "可用：关掉窗口后 Vox 留在托盘，热键照常可用" : "没有可用的托盘：关掉窗口即退出 Vox";
  $("shell").textContent = `${shellNames[s.shell] ?? s.shell} · 进程 ${s.pid}`;
  $("since").textContent = new Date(s.started).toLocaleString("zh-CN");
  $("config-dir").textContent = s.channels.dir;
  $("history-path").textContent = s.historyPath;
  const box = $<HTMLInputElement>("autostart");
  box.checked = s.autostart.enabled;
  box.disabled = false;
  const note = $("autostart-note");
  if (s.autostart.error) note.textContent = "读不出自启项：" + s.autostart.error;
  else if (s.autostart.enabled && s.autostart.shell && s.autostart.shell !== s.shell) {
    note.textContent = `自启项现在指向 ${shellNames[s.autostart.shell] ?? s.autostart.shell} 外壳；关掉再打开会改成当前外壳。`;
  } else note.textContent = "";
}

// ---- 自检 ----
const checkMark: Record<string, string> = { ok: "✓", warn: "!", error: "✗" };
let testTarget: string | undefined;
function resetDiagnosis() {
  testTarget = undefined;
  $<HTMLButtonElement>("model-test").disabled = true;
  $("model-test-note").textContent = "请先点「检查」确认要测试的模型。";
  $("model-test-result").hidden = true;
  $("checks").hidden = true;
}
async function diagnose() {
  resetDiagnosis();
  let d: Diagnosis;
  try {
    d = await call<Diagnosis>("diagnose");
  } catch (e) {
    toast(message(e), true);
    return;
  }
  $("checks").hidden = false;
  $("checks").replaceChildren(
    ...d.checks.map((c) =>
      el("li", { className: "c-" + c.status },
        el("span", { className: "mark", textContent: checkMark[c.status] ?? "?" }),
        el("div", {},
          el("strong", { textContent: c.name }), " " + c.detail,
          ...(c.hint ? [el("p", { className: "note", textContent: c.hint })] : []),
        ),
      ),
    ),
  );
  const btn = $<HTMLButtonElement>("model-test");
  testTarget = d.target;
  btn.disabled = !testTarget;
  $("model-test-note").textContent = d.model
    ? `点击后会向 ${d.model} 发送 1 秒合成音，服务商可能计费。不会录音、写入历史或粘贴文字。`
    : "现在没有能测试的识别模型（见上面「识别模型」一项）。";
}

async function testModel() {
  const target = testTarget;
  if (!target) return;
  const btn = $<HTMLButtonElement>("model-test");
  const out = $("model-test-result");
  btn.disabled = true;
  out.hidden = false;
  out.className = "note";
  out.textContent = "正在测试…";
  try {
    const r = await call<ModelTest>("testModel", { target });
    if (target !== testTarget) return;
    out.textContent = r.message + (r.ok && r.text ? `（返回：${r.text}）` : "");
    out.className = "note " + (r.ok ? "ok" : "error");
  } catch (e) {
    if (target !== testTarget) return;
    out.textContent = message(e);
    out.className = "note error";
    testTarget = undefined;
  } finally {
    btn.disabled = !testTarget;
  }
}

function setupApp() {
  $("diagnose").addEventListener("click", diagnose);
  $("model-test").addEventListener("click", testModel);
  const box = $<HTMLInputElement>("autostart");
  box.addEventListener("change", async () => {
    const enabled = box.checked;
    box.disabled = true;
    await change("setAutostart", { enabled }, enabled ? "已打开登录自启" : "已关闭登录自启");
  });
  $("quit").addEventListener("click", () => bridge.call("quit").catch(showError));
}

// ---- 总的 ----
function render(s: State) {
  if (state && (state.settings.model !== s.settings.model || state.settings.language !== s.settings.language ||
    JSON.stringify(state.channels) !== JSON.stringify(s.channels))) resetDiagnosis();
  state = s;
  renderDictation(s.dictation);
  renderHotkey(s.hotkey, s.settings);
  renderSettings(s);
  renderKeep(s);
  renderHistoryLimit(s);
  renderChannels(s);
  renderApp(s);
}

async function main() {
  try {
    bridge = await connect();
  } catch (e) {
    showError(e);
    return;
  }
  setupTabs();
  setupDictate();
  setupHistory();
  setupModels();
  setupApp();
  let pending = 0;
  bridge.onEvent((ev) => {
    if (ev.name === "dictation") renderDictation(ev.data as Dictation);
    else if (ev.name === "history") {
      if (!$("panel-history").hidden) void loadHistory();
    } else if (ev.name === "changed") {
      // 一次操作可能连着推好几个，合并成一次刷新
      clearTimeout(pending);
      pending = window.setTimeout(refresh, 50);
    }
  });
  // 窗口重新拿到焦点时刷新：自启项、渠道配置可能在别处改过。
  window.addEventListener("focus", () => {
    void refresh();
    void loadMicrophones();
  });
  await refresh();
  await loadMicrophones();
}

main();
