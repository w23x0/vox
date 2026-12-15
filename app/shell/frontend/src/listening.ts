import type { Bridge } from "./bridge.js";
import { make, button, sourceTitle, type Source } from "./workspace.js";

interface Model {
  profile: string; label: string; rate: number; playback: boolean; unavailable?: string;
  ability: { targets?: string[]; text_only?: boolean; text_targets?: string[] };
}
interface State {
  active: boolean; problem?: string; models: Model[] | null;
  options: { program?: string; stream?: number; profile: string; language: string; playback: boolean; overlay: boolean };
}
interface Program { id: string; name: string; detail: string }
const languages: Record<string,string> = {
  zh:"中文",en:"英语",ja:"日语",ko:"韩语",fr:"法语",es:"西班牙语",de:"德语",ru:"俄语",
  it:"意大利语",pt:"葡萄牙语",ar:"阿拉伯语",vi:"越南语",th:"泰语",yue:"粤语",
};

export class ListeningUI {
  private state?: State;
  private programs: Program[] = [];
  private sources: Source[] = [];
  private error = "";
  private source = make("select","");
  private model = make("select","");
  private language = make("input","");
  private targets = make("datalist","");
  private playback = make("input","");
  private overlay = make("input","");
  private action = button("开始翻译",()=>this.toggle(),"primary");
  private hint = make("p","note");
  private problem = make("p","note error");
  private refresh = button("刷新",()=>this.load(true));
  private pending = false;
  constructor(private bridge: Bridge) {
    this.language.type="text";
    this.language.value="zh";this.language.maxLength=35;
    this.language.setAttribute("list","target-languages");
    this.language.autocomplete="off";
    this.targets.id="target-languages";
    this.playback.type=this.overlay.type="checkbox";
    this.overlay.checked=true;
    this.source.onchange=this.model.onchange=this.playback.onchange=()=>this.update();
    this.language.oninput=()=>this.update();
    this.source.className="grow";
    this.source.setAttribute("aria-label","声音来源");
    const form=make("div","plug-card listen-form",
      make("div","row",make("strong","grow","实时翻译"),this.action),
      make("div","row",this.source,this.refresh),
      make("label","", "翻译模型",this.model),
      make("label","", "目标语种",this.language,this.targets),
      make("div","row",make("label","switch",this.overlay,"同时打开悬浮窗"),make("label","switch",this.playback,"播放译音")),
      this.hint,this.problem);
    document.getElementById("listening")!.append(form);
    new MutationObserver(()=>{
      if(!document.getElementById("panel-listen")!.hidden)void this.load(true);
    }).observe(document.getElementById("panel-listen")!,{attributes:true,attributeFilter:["hidden"]});
  }
  async load(devices=false) {
    try {
      this.accept(await this.bridge.call("listening") as State);
      if(devices && !this.state?.active){
        this.programs=(await this.bridge.call("programs") as Program[] | null)??[];
        this.error="";
        this.populate();
      }
    } catch(e) {
      this.error=e instanceof Error ? e.message : String(e);
      this.update();
    }
  }
  setSources(streams: Source[]) {
    const next=streams.filter(s=>s.kind==="voice");
    if(JSON.stringify(next)===JSON.stringify(this.sources))return;
    this.sources=next;
    this.populate();
  }
  accept(s: State) {
    const first=!this.state;
    const selected=s.active||first ? s.options.profile : this.model.value;
    this.state=s;
    if((s.active||first)&&s.options.language){
      this.language.value=s.options.language;
      this.playback.checked=s.options.playback;
      this.overlay.checked=s.options.overlay;
    }
    this.model.replaceChildren();
    for(const m of s.models??[]) {
      const option=new Option(m.label+(m.unavailable?" · "+m.unavailable:""),m.profile);
      option.disabled=!!m.unavailable;
      this.model.add(option);
    }
    if(!this.model.length)this.model.add(new Option("请先在模型页添加实时翻译模型",""));
    if(selected && s.models?.some(m=>m.profile===selected))this.model.value=selected;
    this.populate();
  }
  private populate(){
    const s=this.state;
    const selected=(s?.active||!this.source.value)&&s?.options.program ? "program:"+s.options.program :
      (s?.active||!this.source.value)&&s?.options.stream ? "stream:"+s.options.stream : this.source.value;
    this.source.replaceChildren(new Option("选择正在发声的程序或插件",""));
    for(const item of this.programs)this.source.add(new Option(item.name+(item.detail?" · "+item.detail:""),"program:"+item.id));
    for(const item of this.sources)this.source.add(new Option(sourceTitle(item)+" · "+item.rate+" Hz","stream:"+item.id));
    if(selected && s?.active && !Array.from(this.source.options).some(o=>o.value===selected)){
      this.source.add(new Option(s.options.program??"插件声音",selected));
    }
    this.source.value=selected;
    if(this.source.selectedIndex<0)this.source.selectedIndex=0;
    this.update();
  }
  private update(){
    const m=this.state?.models?.find(m=>m.profile===this.model.value);
    const on=!!this.state?.active;
    if(!m?.playback)this.playback.checked=false;
    const targets=!this.playback.checked&&m?.ability.text_only&&m.ability.text_targets?.length ? m.ability.text_targets : m?.ability.targets;
    this.targets.replaceChildren(...(targets??Object.keys(languages)).map(lang=>new Option(languages[lang]??lang,lang)));
    const source=this.sources.find(s=>"stream:"+s.id===this.source.value);
    const lang=this.language.value.trim().toLowerCase();
    const why=!m ? "请先在模型页配置实时语音翻译模型。" : m.unavailable ? m.unavailable :
      source&&m.rate!==source.rate ? "这个模型需要 "+m.rate+" Hz 声音。" :
      !lang || targets?.length && !targets.includes(lang) ? "请选择模型支持的目标语种。" : "";
    this.hint.textContent=on ? "翻译中。关闭悬浮窗仍会继续调用模型，点「停止翻译」结束。" :
      why || "仅将选中的声音交给模型，使用自己的额度。"+(!this.playback.checked&&!m?.ability.text_only?"此模型仍会生成译音，可能计费。":"");
    this.problem.textContent=this.state?.problem || (source||on ? "" : this.error);
    this.action.disabled=this.pending||(!on&&(!this.source.value||!!why));
    this.action.textContent=on?"停止翻译":"开始翻译";
    this.action.className=on?"danger":"primary";
    for(const control of [this.source,this.model,this.overlay,this.language,this.playback,this.refresh])control.disabled=on||this.pending;
    if(!m?.playback)this.playback.disabled=true;
  }
  private async toggle(){
    if(this.pending)return;
    this.pending=true;this.error="";this.update();
    try {
      const input=this.source.value;
      const options={
        ...(input.startsWith("stream:") ? {stream:Number(input.slice(7))} : {program:input.slice(8)}),
        profile:this.model.value,language:this.language.value.trim().toLowerCase(),playback:this.playback.checked,overlay:this.overlay.checked,
      };
      this.accept(await (this.state?.active ? this.bridge.call("stopListening") : this.bridge.call("listen",options)) as State);
    }catch(e){this.error=e instanceof Error?e.message:String(e);}
    finally{this.pending=false;this.update();if(this.error)this.problem.textContent=this.error;}
  }
}
