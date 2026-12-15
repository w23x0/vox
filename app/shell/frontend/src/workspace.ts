import { ListeningUI } from "./listening.js";
import type { Bridge } from "./bridge.js";

type Scope = "local" | "private" | "public";
interface Port { id: string; name: string; kind: string; scope: Scope; language?: string; received?: boolean }
interface Manifest {
  id: string; name: string; description?: string; page?: boolean;
  settings?: { id: string; label: string; default?: string; hint?: string }[];
  inputs?: Port[]; outputs?: Port[];
}
interface Request { port: Port; target: string; revision: number; language?: string; stream: number }
interface Page {
  title: string; detail?: string;
  rows?: { label: string; text: string }[];
  actions?: { id: string; label: string; input?: string }[];
}
interface Plugin {
  manifest: Manifest; settings: Record<string, string>; enabled: boolean; running: boolean; ready: boolean;
  status?: string; problem?: string; page?: Page; requests: Request[];
}
interface Package { manifest: Manifest; path: string }
export interface Source {
  id: number; name: string; provider?: string; kind: string; language?: string; session?: string; source?: string; received?: boolean; rate?: number;
}
export interface Overlay {
  stream: number; name: string;
  lines: { id: string; role: string; speaker?: string; text: string; final: boolean }[] | null;
}
export interface Workspace {
  revision: number; paused: boolean; problem?: string; plugins: Plugin[]; streams: Source[]; overlay: Overlay;
}

const scopes: Record<Scope,string> = { local: "仅自己", private: "指定对象", public: "公开" };
const kinds: Record<string,string> = { captions: "字幕", voice: "声音", text: "文字", image: "图片" };
const $ = (id: string) => document.getElementById(id)!;
export function make<K extends keyof HTMLElementTagNameMap>(tag: K, cls: string, ...children: (Node|string)[]) {
  const item = document.createElement(tag);
  item.className = cls;
  item.append(...children);
  return item;
}
export function button(label: string, fn: () => unknown, cls = "") {
  const item = make("button", cls, label);
  item.type = "button";
  item.addEventListener("click", () => void fn());
  return item;
}
const note = (text = "") => make("p", "note", text);
const heading = (text: string) => make("h2", "group-heading", text);
export const sourceTitle = (s: Source) => [s.name, s.language, s.source?.slice(0, 10), s.received ? "收到" : ""].filter(Boolean).join(" · ");
const wanted = (r: Request) => [kinds[r.port.kind], r.language].filter(Boolean).join(" · ");

// 所有来自进程的内容均作为纯文本处理。插件只可收到自己的操作名与对应输入。
function icon(m: Manifest) {
  const type = m.inputs?.some(i => i.received) ? "network" : m.outputs?.some(o => o.scope === "public") ? "chat" : "note";
  const box = make("span", "plug-icon " + type);
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  const paths = {
    network: "M10 13a5 5 0 0 0 7 .4l3-3a5 5 0 0 0-7-7l-1.7 1.7M14 11a5 5 0 0 0-7-.4l-3 3a5 5 0 0 0 7 7l1.7-1.7",
    note: "M6 3H18Q20 3 20 5V15L14 21H6Q4 21 4 19V5Q4 3 6 3ZM14 21V16Q14 15 15 15H20M8 8H16M8 12H12",
    chat: "M5 4H19Q21 4 21 6V15Q21 17 19 17H10L5 21V17Q3 17 3 15V6Q3 4 5 4ZM7 9H17M7 13H13",
  };
  const path = document.createElementNS(svg.namespaceURI, "path");
  path.setAttribute("d", paths[type]);
  svg.append(path);
  box.append(svg);
  return box;
}

export class WorkspaceUI {
  private w?: Workspace;
  private listen: ListeningUI;
  private packages: Package[] = [];
  private selected = "";
  private outline = "";
  private currentPage = "";
  private preview = "";
  private currentActions = "";
  private focusPage = "";
  private drafts = new Map<string,Record<string,string>>();

  constructor(private bridge: Bridge, private toast: (text: string, error?: boolean) => void) {
    this.listen = new ListeningUI(bridge);
    $("mic-active").onclick=()=>this.change("collaborationMic",{enabled:false});
    $("outbound").onclick = () => this.pause();
  }
  async start() {
    try {
      this.packages = await this.bridge.call("pluginPackages") as Package[];
      this.render(await this.bridge.call("workspace") as Workspace, true);
    } catch (e) { this.fail(e); }
  }
  event(name: string, value: unknown) {
    if (name === "workspace") this.render(value as Workspace);
    else if (name==="listening") this.listen.accept(value as Parameters<ListeningUI["accept"]>[0]);
  }
  private fail(e: unknown) {
    this.toast(e instanceof Error ? e.message : String(e), true);
  }
  private async change(method: string, args: unknown) {
    try {
      const w = await this.bridge.call(method,args) as Workspace;
      this.render(w);
      return w;
    } catch (e) {
      this.fail(e);
      try { this.render(await this.bridge.call("workspace") as Workspace, true); } catch { /* 保留首次失败原因 */ }
      return null;
    }
  }
  private pause() {
    if (this.w) void this.change("pauseSending", { paused: !this.w.paused });
  }
  private open(id: string) {
    if (this.selected !== id) $("plugin-detail").replaceChildren();
    this.selected = id;
    this.focusPage = "";
    this.currentPage = this.currentActions = "";
    if (this.w) this.render(this.w, true);
    $(id ? "back-plugins" : "install-folder").focus({ preventScroll: true });
    window.scrollTo(0,0);
  }
  private async install(path?: string) {
    try {
      path ??= await this.bridge.call("choosePlugin") as string;
      if (!path) return;
      const before = new Set(this.w?.plugins.map(p => p.manifest.id));
      const w = await this.change("installPlugin", {path});
      const added = w?.plugins.find(p => !before.has(p.manifest.id));
      if (added) this.open(added.manifest.id);
    } catch (e) { this.fail(e); }
  }

  private render(w: Workspace, force = false) {
    if (this.w && this.w.revision > w.revision) w = this.w;
    this.w = w;
    // 字幕更新不会重建选择框、设置表单或正在输入的页面。
    const next = JSON.stringify([w.paused,w.problem,w.streams,w.plugins.map(({page,...rest}) => rest)]);
    const plugin = w.plugins.find(p => p.manifest.id === this.selected);
    if (!plugin) this.selected = "";
    if (next !== this.outline || force) {
      this.outline = next;
      this.listen.setSources(w.streams);
      const mic=w.streams.some(s=>!s.provider && s.kind==="voice");
      $("mic-active").hidden=!mic;
      if ($("mic-source").dataset.active!==String(mic)){
        $("mic-source").dataset.active=String(mic);
        $("mic-source").replaceChildren(make("div","plug-card row",
          make("div","grow",make("strong","","协作麦克风"),note(mic ?
            "正在采集。暂停外发会保留本机输入，关闭麦克风会结束依赖它的翻译。" :
            "沿用语音输入页选择的设备。开启后可作为翻译或插件的来源，默认不外发。")),
          button(mic?"关闭麦克风":"开启麦克风",()=>this.change("collaborationMic",{enabled:!mic}),mic?"danger":"")));
      }
      const active = w.plugins.flatMap(p=>p.requests).filter(r=>r.stream && r.port.scope !== "local").length;
      const send = $("outbound");
      send.hidden = !w.paused && !active;
      send.textContent = w.paused ? "恢复外发" : "暂停外发 · " + active;
      send.classList.toggle("paused", w.paused);
      send.title = w.paused ? "恢复后只发送新内容" : "暂停所有插件经 Vox 对外发送";
      $("plugin-overview").hidden = !!plugin;
      $("plugin-detail").hidden = !plugin;
      if (plugin) this.detail(plugin);
      else this.overview(w,active);
    }
    if (plugin?.page) this.page(plugin);
    const preview = JSON.stringify([w.overlay,w.streams]);
    if (preview !== this.preview || force) {
      this.preview = preview;
      this.captions(w);
      const quick = document.getElementById("quick-overlay");
      if (quick) {
        for (const el of Array.from(quick.querySelectorAll("button"))) {
          el.textContent = Number(el.dataset.stream) === w.overlay.stream ? "关闭悬浮窗" : "悬浮显示";
        }
      }
    }
  }

  private overview(w: Workspace, active: number) {
    const wrap = $("plugin-overview");
    const title = w.paused ? "对外发送已暂停" : active ? "正在向 " + active + " 个去向发送" : "当前没有对外发送";
    const list = make("div", "plug-stack");
    list.append(make("div", "send-bar" + (w.paused ? " paused" : ""),
      make("div", "grow", make("strong","",title), note(w.paused ? "接收与本机显示继续。恢复后只发送新内容。" : "只控制 Vox 经插件分发的内容。")),
      button(w.paused ? "恢复发送" : "暂停对外发送", () => this.pause())));
    if (w.problem) list.append(make("p","error",w.problem));
    const install = button("从文件夹安装", () => this.install(), "flat");
    install.id = "install-folder";
    list.append(make("div","row",make("h2","grow group-heading","已安装 · " + w.plugins.length),install));
    if (!w.plugins.length) list.append(make("div","plugin-empty","可以从下面的可选插件开始，或选择含有 plugin.json 的文件夹。"));
    for (const p of w.plugins) {
      const m = p.manifest;
      const title = button("", () => this.open(m.id), "plug-open");
      title.append(icon(m), make("div","grow",make("strong","",m.name),note(this.status(p))));
      title.setAttribute("aria-label","打开" + m.name);
      const card = make("div","plug-card",make("div","row",title,this.toggle(p)));
      for (const r of p.requests.filter(r=>r.stream)) {
        const source = w.streams.find(s=>s.id===r.stream);
        card.append(make("div","plug-route",make("span","scope "+r.port.scope,scopes[r.port.scope]),
          make("span","grow", (source ? sourceTitle(source) : wanted(r)) + " → " + r.target),
          button("停止",()=>this.bind(p,r,0),"small")));
      }
      list.append(card);
    }
    const optional = this.packages.filter(pkg=>!w.plugins.some(p=>p.manifest.id===pkg.manifest.id));
    if (optional.length) list.append(heading("可选插件"));
    for (const {manifest:m,path} of optional) {
      const install = button("安装",()=>this.install(path));
      install.setAttribute("aria-label","安装"+m.name);
      list.append(make("div","plug-card row",icon(m),make("div","grow",make("strong","",m.name),note(m.description)),install));
    }
    list.append(note("插件以你的系统用户身份独立运行。请只启用可信的软件。"));
    wrap.replaceChildren(list);
  }
  private status(p: Plugin) {
    return p.problem || p.status || (p.ready ? "运行中" : p.running ? "正在启动…" : "已停用");
  }
  private toggle(p: Plugin) {
    const b = button(p.running ? "停用" : p.enabled ? "重新启动" : "启用",async()=>{
      this.focusPage = !p.running && this.selected === p.manifest.id ? p.manifest.id : "";
      await this.change("enablePlugin",{id:p.manifest.id,enabled:!p.running});
    },p.running ? "" : "primary");
    b.setAttribute("aria-label", b.textContent + p.manifest.name);
    return b;
  }

  private detail(p: Plugin) {
    const m=p.manifest;
    const back=button("‹  全部插件",()=>this.open(""),"flat");
    back.id="back-plugins";
    const top=make("div","row",icon(m),make("div","grow",make("strong","plug-title",m.name),note(this.status(p))),this.toggle(p));
    const list=make("div","plug-stack",make("div","row",back),top,note(m.description));
    if(p.problem) list.append(make("p","error",p.problem));
    if(!p.running) {
      const rights = [
        ...(m.inputs??[]).map(s=>(s.received ? "接收" : "取得")+kinds[s.kind]),
        ...(m.outputs??[]).map(d=>kinds[d.kind]+" · "+scopes[d.scope]),
      ];
      list.append(make("div","plug-card",make("strong","","启用前确认"),note("插件以当前用户身份运行，请只启用可信来源。启用后还要单独选择发往各处的内容。"),
        make("div","tag-list",...rights.map(v=>make("span","badge",v)))));
    }
    // 其他插件上线或切换暂停时保留当前页面和输入草稿。
    const existing=document.getElementById("plugin-page");
    const keep=!!p.page && existing?.dataset.owner===m.id;
    const page=keep ? existing : make("div","plug-card plug-page");
    const editing=keep && page.contains(document.activeElement) ? document.activeElement as HTMLElement : null;
    page.dataset.owner=m.id;
    page.id="plugin-page";
    page.hidden=!p.page;
    list.append(page);
    const own = this.w!.streams.filter(s=>s.provider===m.id && s.kind==="captions");
    if(own.length){
      const quick=make("div","plug-stack");
      quick.id="quick-overlay";
      for(const s of own){
        const show=button(this.w?.overlay.stream===s.id?"关闭悬浮窗":"悬浮显示",
          ()=>this.change("setOverlay",{stream:this.w?.overlay.stream===s.id?0:s.id}));
        show.dataset.stream=String(s.id);
        quick.append(make("div","row",make("span","grow note",sourceTitle(s)),show));
      }
      list.append(quick);
    }
    if(!keep)this.currentPage=this.currentActions="";
    if(p.requests.length) {
      list.append(heading("去向"));
      for(const r of p.requests) list.append(this.route(p,r));
    }
    if(m.settings?.length) {
      const details=make("details","plug-card");
      details.open=!p.running || this.drafts.has(m.id);
      const form=make("form","plug-form");
      for(const f of m.settings) {
        const input=make("input","");
        input.type="text";input.autocomplete="off";input.spellcheck=false;
        input.value=(this.drafts.get(m.id)??p.settings)[f.id]??"";
        input.placeholder=f.hint??"";
        input.oninput=()=>this.drafts.set(m.id,{...p.settings,...this.drafts.get(m.id),[f.id]:input.value});
        form.append(make("label","",f.label,input));
      }
      const save=make("button","",p.running ? "保存并重新启动" : "保存设置");
      form.append(make("div","row",save));
      form.onsubmit=async event=>{
        event.preventDefault();
        const settings=this.drafts.get(m.id)??p.settings;
        if(await this.change("configurePlugin",{id:m.id,settings})){
          this.drafts.delete(m.id);
          this.toast("插件设置已保存");
        }
      };
      details.append(make("summary","","插件设置"),form);
      list.append(details);
    }
    const tools=make("div","row",make("span","note grow",m.id));
    const remove=button("移除插件",()=>{
      remove.hidden=true;
      const cancel=button("取消",()=>{remove.hidden=false;cancel.remove();confirm.remove();});
      const confirm=button("确认移除",async()=>{
        if(await this.change("removePlugin",{id:m.id})) {
          this.drafts.delete(m.id);this.open("");
        }
      },"danger");
      tools.append(cancel,confirm);
    },"flat danger");
    tools.append(remove);
    list.append(tools);
    $("plugin-detail").replaceChildren(list);
    editing?.focus({preventScroll:true});
  }
  private bind(p: Plugin,r: Request,stream: number) {
    return this.change("bindOutput",{id:p.manifest.id,port:r.port.id,revision:r.revision,stream});
  }
  private route(p: Plugin,r: Request) {
    const scope=r.port.scope;
    const card=make("div","plug-card",
      make("div","row",make("span","scope "+scope,scopes[scope]),make("strong","grow",r.target)),
      note(wanted(r)+(this.w?.paused && scope!=="local" ? " · 对外发送已暂停" : "")));
    const sources=this.w!.streams.filter(s=>s.kind===r.port.kind && (!r.language || r.language===s.language));
    if(!sources.length) {card.append(note("等待符合要求的内容。"));return card;}
    const picker=make("select","grow");
    picker.setAttribute("aria-label",r.port.name+"的内容来源");
    picker.add(new Option("选择内容来源","0"));
    for(const s of sources) picker.add(new Option(sourceTitle(s),String(s.id)));
    picker.value=String(r.stream);
    const action=button("",()=>this.bind(p,r,+picker.value===r.stream ? 0 : +picker.value));
    function changed(){
      const same=r.stream===+picker.value;
      action.textContent=same && r.stream ? "停止" : scope==="local" ? "在此显示" : scope==="public" ? "允许公开发送" : "允许发送";
      action.className=same && r.stream ? "" : scope==="public" ? "danger" : "primary";
      action.disabled=!+picker.value;
    }
    picker.onchange=changed;
    changed();
    card.append(make("div","row bind-row",picker,action));
    return card;
  }
  private page(p: Plugin) {
    const page=p.page!;
    const wrap=$("plugin-page");
    wrap.hidden=false;
    const controls=JSON.stringify(page.actions??[]);
    if(this.currentActions!==controls) {
      this.currentActions=controls;
      this.currentPage="";
      const header=make("div","");
      const actions=make("div","row page-actions");
      const rows=make("div","plug-rows");
      rows.setAttribute("aria-live","polite");
      for(const a of page.actions??[]){
        const run=(value="")=>this.change("pluginAction",{id:p.manifest.id,action:a.id,value});
        if(!a.input){actions.append(button(a.label,()=>run()));continue;}
        const input=make("input","grow");
        input.type="text";
        input.placeholder=a.input;
        input.setAttribute("aria-label",a.input);
        input.maxLength=2000;
        const submit=make("button","primary",a.label);
        const form=make("form","row",input,submit);
        form.onsubmit=async event=>{
          event.preventDefault();
          const v=input.value;
          if(!v.trim()||submit.disabled)return;
          submit.disabled=true;
          if(await run(v) && v===input.value) input.value="";
          submit.disabled=false;
          input.focus();
        };
        actions.append(form);
      }
      wrap.replaceChildren(header,actions,rows);
      if(this.focusPage===p.manifest.id){
        this.focusPage="";
        actions.querySelector<HTMLElement>("input,button")?.focus({preventScroll:true});
      }
    }
    const next=JSON.stringify(page);
    if(this.currentPage===next)return;
    this.currentPage=next;
    wrap.firstElementChild!.replaceChildren(make("strong","",page.title),note(page.detail));
    wrap.lastElementChild!.replaceChildren(...(page.rows??[]).map(r=>
      make("div","plug-line",make("span","note",r.label),make("p","",r.text))));
  }
  private captions(w: Workspace) {
    const sources=w.streams.filter(s=>s.kind==="captions");
    const o=w.overlay;
    const body=$("local-subs");
    const change=(stream: number)=>this.change("setOverlay",{stream});
    const stamp=JSON.stringify([sources,o.stream]);
    if(body.dataset.stamp!==stamp){
      body.dataset.stamp=stamp;
      const list=make("div","plug-stack",heading("悬浮字幕"));
      if(!sources.length){
        list.append(make("div","plugin-empty","收到的字幕和本机翻译结果会出现在这里。"));
      }
      for(const s of sources) {
        const on=o.stream===s.id;
        list.append(make("div","plug-card row",make("div","grow",make("strong","",sourceTitle(s)),
          note(s.received ? "已收到译文，直接显示" : "本机字幕")),
          button(on ? "关闭悬浮窗" : o.stream ? "切换到此处" : "打开悬浮窗",()=>change(on ? 0 : s.id),on ? "" : "primary")));
      }
      const lines=make("div","caption-sample");
      lines.id="caption-lines";
      list.append(lines);
      body.replaceChildren(list);
    }
    const lines=$("caption-lines");
    lines.hidden=!o.stream;
    if(o.stream) {
      lines.replaceChildren(...(o.lines??[]).slice(-3).map(c=>
        make("p",c.final ? "" : "preview",c.speaker ? c.speaker+"  " : "",c.text)));
      if(!lines.childElementCount)lines.textContent="等待下一句…";
    }
  }
}
