import { ListeningUI } from "./listening.js";
import type { Bridge } from "./bridge.js";
import { ViewFrame, ref, type ViewInfo, type ViewSpec, type Placement } from "./view.js";

type Scope = "local" | "private" | "public";
interface Port { id: string; name: string; kind: string; scope: Scope; language?: string; received?: boolean }
interface Manifest {
  id: string; name: string; description?: string; entry?: string; views?: ViewSpec[];
  settings?: { id: string; label: string; default?: string; hint?: string }[];
  inputs?: Port[]; outputs?: Port[];
}
interface Request { port: Port; target: string; revision: number; language?: string; stream: number }
interface Plugin {
  manifest: Manifest; settings: Record<string, string>; enabled: boolean; running: boolean; ready: boolean;
  status?: string; problem?: string; views: ViewInfo[]; requests: Request[];
}
interface Package { manifest: Manifest; path: string }
export interface Source {
  id: number; name: string; provider?: string; kind: string; language?: string; session?: string; source?: string; track?: string; speaker?: string; received?: boolean; rate?: number;
}
export interface Workspace {
  revision: number; paused: boolean; problem?: string; plugins: Plugin[]; streams: Source[];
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
export const sourceTitle = (s: Source) => {
  const identity = s.speaker || (s.source !== "desktop" ? s.source?.slice(0, 10) : "");
  return [s.name, identity, s.track, s.language, s.received ? "收到" : "", "#"+s.id].filter(Boolean).join(" · ");
};
const sourceDetails = (s: Source) => [s.session, s.source, s.track, s.speaker].filter(Boolean).join(" · ");
const wanted = (r: Request) => [kinds[r.port.kind], r.language].filter(Boolean).join(" · ");

// 宿主只把清单与路由中的名称当作文字。插件页面在独立框架中绘制。
function icon(m: Manifest) {
  const type = !m.entry ? "display" : m.inputs?.some(i => i.received) ? "network" : m.outputs?.some(o => o.scope === "public") ? "chat" : "note";
  const box = make("span", "plug-icon " + type);
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  const paths = {
    display: "M3 5H21V18H3ZM6 11H11M6 14H14M16 14H18M8 21H16",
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
  private page?: { key: string; frame: ViewFrame };
  private activeView = "";
  private positions = new Map<string,Placement>();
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
    if (this.selected !== id) this.unmount();
    this.selected = id;
    this.activeView = "";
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
    const next = JSON.stringify([w.paused,w.problem,w.streams,w.plugins.map(p=>({...p,views:p.views.map(({revision,...rest})=>rest)}))]);
    const plugin = w.plugins.find(p => p.manifest.id === this.selected);
    if (!plugin) { this.selected = ""; this.unmount(); }
    if (next !== this.outline || force) {
      this.outline = next;
      this.listen.setSources(w.streams);
      this.liveOutputs(w);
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
    const current = plugin?.views.find(v => v.view === this.activeView);
    if (current) void this.page?.frame.update(current.revision);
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
      for (const v of p.views) {
        if (!v.streams.length && !v.window && !v.layer) continue;
        const parts = [v.streams.length ? v.streams.length+" 路内容" : "", v.window?"独立窗口":"", v.layer?"正在悬浮":""].filter(Boolean);
        card.append(make("div","plug-route",make("span","scope local",scopes.local),
          make("span","grow",parts.join(" · ")),
          ...(v.layer?[button("隐藏悬浮层",()=>this.change("viewLayer",{...ref(v),place:null}),"small")]:[])));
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
    list.append(note("带有可执行程序的插件可以访问当前用户的文件和网络。请只启用可信来源。"));
    wrap.replaceChildren(list);
  }
  private status(p: Plugin) {
    return p.problem || p.status || (p.ready ? "运行中" : p.running ? "正在启动…" : "已停用");
  }
  private toggle(p: Plugin) {
    const b = button(p.running ? "停用" : p.enabled ? "重新启动" : "启用",async()=>{
      await this.change("enablePlugin",{id:p.manifest.id,enabled:!p.running});
    },p.running ? "" : "primary");
    b.setAttribute("aria-label", b.textContent + p.manifest.name);
    return b;
  }

  private detail(p: Plugin) {
    const m=p.manifest;
    const oldFocus=(document.activeElement as HTMLElement|null)?.id;
    const back=button("‹  全部插件",()=>this.open(""),"flat");
    back.id="back-plugins";
    const toggle=this.toggle(p);
    toggle.id="toggle-plugin";
    const top=make("div","row",icon(m),make("div","grow",make("strong","plug-title",m.name),note(this.status(p))),toggle);
    const title=make("div","plug-stack",make("div","row",back),top,note(m.description));
    const list=make("div","plug-stack");
    if(p.problem) list.append(make("p","error",p.problem));
    if(!p.running) {
      const rights = [
        ...(m.inputs??[]).map(s=>(s.received ? "接收" : "取得")+kinds[s.kind]),
        ...(m.outputs??[]).map(d=>kinds[d.kind]+" · "+scopes[d.scope]),
        ...(m.views??[]).flatMap(v=>v.accepts??[]).map(k=>kinds[k]+" · 本机显示"),
      ];
      list.append(make("div","plug-card",make("strong","","启用前确认"),note(m.entry ? "独立程序可以访问当前用户的文件和网络。启用后仍需逐项允许 Vox 向它提供内容。" : "只加载本地页面。启用后由你选择它可以显示的内容。"),
        make("div","tag-list",...rights.map(v=>make("span","badge",v)))));
    }
    const detail=$("plugin-detail");
    if (!detail.childElementCount) {
      for (const section of ["plugin-title","view-tabs","view-body","plugin-tools"]) {
        const block = make("div","plug-stack");
        block.id=section;
        detail.append(block);
      }
    }
    $("plugin-title").replaceChildren(title);
    this.view(p);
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
      const save=make("button","",p.running && m.entry ? "保存并重新启动" : "保存设置");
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
    $("plugin-tools").replaceChildren(list);
    if (oldFocus && document.activeElement===document.body) document.getElementById(oldFocus)?.focus({preventScroll:true});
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
    for (const s of sources) {
      const option = new Option(sourceTitle(s),String(s.id));
      option.title = sourceDetails(s);
      picker.add(option);
    }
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

  private unmount() {
    this.page?.frame.close();
    this.page = undefined;
    document.getElementById("view-body")?.replaceChildren();
    document.getElementById("view-tabs")?.replaceChildren();
  }
  private view(p: Plugin) {
    const v = p.views.find(item => item.view === this.activeView) ?? p.views[0];
    const specs = p.manifest.views ?? [];
    const spec = specs.find(item => item.id === v?.view);
    if (!v || !spec) { this.unmount(); return; }
    this.activeView = v.view;
    const key = JSON.stringify(ref(v));
    // 移动 iframe 会重建浏览上下文。更新按钮、开关和订阅时保留页面本身及输入焦点。
    if (this.page?.key !== key) {
      this.unmount();
      const bar = make("div","view-bar row");
      bar.id = "view-actions";
      const frame = new ViewFrame(this.bridge, ref(v), spec, "inline", e => this.fail(e));
      const sources = make("div","view-sources");
      sources.id = "view-sources";
      const controls = make("div","view-controls plug-stack");
      controls.id = "view-controls";
      $("view-body").append(make("div","view-card",bar,sources,frame.frame,controls));
      this.page = { key, frame };
    }
    if (specs.length > 1) {
      const tabs = specs.map(item => {
        const choose = button(item.name, () => {
          this.activeView = item.id;
          if (this.w) this.render(this.w, true);
        });
        choose.setAttribute("aria-pressed", String(item.id === v.view));
        return choose;
      });
      $("view-tabs").replaceChildren(make("div","row",...tabs));
    }
    const bar = $("view-actions");
    const toggle = button(v.window ? "关闭独立窗口" : "独立打开", () =>
      this.change("viewWindow",{...ref(v),open:!v.window,window:v.window}),"flat");
    toggle.id="toggle-window";
    bar.replaceChildren(make("strong","grow",spec.name),toggle);
    const controls = $("view-controls");
    controls.replaceChildren();
    if (spec.overlay) {
      const layout = this.placement(spec,v);
      const layer = button(v.layer ? "隐藏悬浮层" : "悬浮显示", () =>
        this.change("viewLayer",{...ref(v),place:v.layer ? null : layout.read()}),v.layer?"":"primary");
      layer.id="toggle-layer";
      bar.append(layer);
      if (v.problem) controls.append(make("p","error",v.problem));
      controls.append(layout.panel);
    }
    const choices = $("view-sources");
    choices.replaceChildren();
    choices.hidden = !spec.accepts?.length;
    if (spec.accepts?.length) {
      const streams = this.w!.streams.filter(s => spec.accepts?.includes(s.kind));
      choices.append(make("strong","","显示内容"));
      if (!streams.length) choices.append(note("等待"+spec.accepts.map(k=>kinds[k]).join("或")+"来源。"));
      for (const s of streams) {
        const input = make("input","");
        input.type = "checkbox";
        input.id = "view-source-"+s.id;
        input.checked = v.streams.includes(s.id);
        input.onchange = () => this.change("viewSource", {...ref(v),stream:s.id,enabled:input.checked});
        const choice = make("label","switch",input,sourceTitle(s));
        choice.title = sourceDetails(s);
        choices.append(choice);
      }
    }
    controls.hidden = !controls.childElementCount;
  }

  private placement(spec: ViewSpec,v: ViewInfo) {
    const key = JSON.stringify([v.id,v.view]);
    const place = v.layer ?? this.positions.get(key) ?? {
      anchor:"bottom",offset:64,width:spec.width??720,height:spec.height??200
    };
    const anchor = make("select","");
    anchor.add(new Option("屏幕底部","bottom"));
    anchor.add(new Option("屏幕顶部","top"));
    anchor.value = place.anchor;
    const number = (value: number,min: number,max: number) => {
      const n = make("input","");
      n.type = "number"; n.min=String(min); n.max=String(max); n.value=String(value); n.required=true;
      return n;
    };
    const offset = number(place.offset,0,1200);
    const width = number(place.width,160,3840);
    const height = number(place.height,48,2160);
    const panel = make("details","placement");
    const form = make("form","placement-form",
      make("label","","位置",anchor), make("label","","边距",offset),
      make("label","","宽度",width), make("label","","高度",height));
    const read = () => ({anchor:anchor.value,offset:+offset.value,width:+width.value,height:+height.value});
    form.oninput = () => { if (form.checkValidity()) this.positions.set(key,read()); };
    if (v.layer) form.append(make("button","", "应用位置"));
    form.onsubmit = event => {
      event.preventDefault();
      this.positions.set(key,read());
      if (v.layer) void this.change("viewLayer",{...ref(v),place:read()});
    };
    panel.append(make("summary","","悬浮位置和大小"), form,
      note("单位为逻辑像素。悬浮层不接收点击和键盘输入，也可从托盘隐藏。"));
    return { panel,read };
  }

  private liveOutputs(w: Workspace) {
    const out = $("live-outputs");
    const stacks = make("div","plug-stack");
    const open = (id: string, view?: string) => {
      $("tab-plugins").click();
      this.open(id);
      if (view && this.w) {
        this.activeView=view;
        this.render(this.w,true);
      }
    };
    for (const s of w.streams.filter(s=>s.kind!=="voice")) {
      const card=make("div","plug-card",make("strong","",sourceTitle(s)));
      const links=make("div","row");
      for (const p of w.plugins) {
        for (const view of p.views) {
          const spec = p.manifest.views?.find(a=>a.id===view.view);
          if (!spec?.accepts?.includes(s.kind)) continue;
          const selected = view.streams.includes(s.id);
          const name = p.views.length===1 ? p.manifest.name : p.manifest.name+" · "+spec.name;
          links.append(button((selected ? "正在显示 · " : "")+name,()=>open(view.id,view.view),"flat"));
        }
        if (p.requests.some(r=>r.port.scope==="local" && r.port.kind===s.kind && (!r.language||r.language===s.language))) {
          links.append(button(p.manifest.name,()=>open(p.manifest.id),"flat"));
        }
      }
      if (!links.childElementCount) links.append(button("选择显示插件",()=>open(""),"flat"));
      card.append(links);
      stacks.append(card);
    }
    if (stacks.childElementCount) stacks.prepend(heading("可用内容"));
    out.replaceChildren(stacks);
  }
}
