import type { Bridge } from "./bridge.js";

export interface ViewSpec {
  id: string; name: string; width?: number; height?: number;
  overlay?: boolean; accepts?: string[];
}
export interface Placement { anchor: string; offset: number; width: number; height: number }
export interface ViewRef { id: string; instance: number; view: string }
export interface ViewInfo extends ViewRef {
  revision: number; window: number; streams: number[]; layer?: Placement; problem?: string;
}
export function ref({ id, instance, view }: ViewInfo): ViewRef {
  return { id, instance, view };
}

// 可信容器持有桌面桥接。插件只拿到专属管道，消息体不能指定方法、目标或来源。
export class ViewFrame {
  readonly frame = document.createElement("iframe");
  private port?: MessagePort;
  private wanted = 0;
  private shown = 0;
  private busy = false;
  private closed = false;
  constructor(private bridge: Bridge, private owner: ViewRef, spec: ViewSpec, mode: "inline" | "window",
              private fail: (e: unknown) => void) {
    const frame = this.frame;
    frame.sandbox.add("allow-scripts");
    frame.title = spec.name;
    frame.referrerPolicy = "no-referrer";
    frame.setAttribute("allow", "camera 'none'; microphone 'none'; geolocation 'none'; clipboard-read 'none'; clipboard-write 'none'");
    frame.className = "view-frame";
    frame.height = String(Math.min(560, spec.height ?? 320));
    frame.addEventListener("load", () => void this.attach(mode), { once: true });
    frame.src = "frame.html";
  }
  private async attach(mode: string) {
    try {
      const bundle = await this.bridge.call("viewBundle", this.owner);
      if (this.closed || !this.frame.contentWindow) return;
      const {port1,port2} = new MessageChannel();
      this.port = port1;
      port1.onmessage = event => {
        if (this.closed || typeof event.data !== "string" || event.data.length > 65536) return;
        try {
          const value: unknown = JSON.parse(event.data);
          void this.bridge.call("viewEvent", { ...this.owner, value }).catch(this.fail);
        } catch (e) { this.fail(e); }
      };
      this.frame.contentWindow.postMessage({ mode, bundle }, "*", [port2]);
      void this.update(this.wanted);
    } catch (e) { if (!this.closed) this.fail(e); }
  }
  async update(revision: number) {
    this.wanted = Math.max(revision, this.wanted);
    if (this.busy || this.closed || !this.port) return;
    this.busy = true;
    try {
      while (!this.closed && this.shown < this.wanted) {
        const data = await this.bridge.call("viewData", this.owner) as { revision: number };
        if (this.closed || data.revision <= this.shown) break;
        this.shown = data.revision;
        if (this.shown >= this.wanted) this.port.postMessage(data);
      }
    } catch (e) { if (!this.closed) this.fail(e); }
    finally { this.busy = false; }
  }
  close() {
    this.closed = true;
    this.port?.close();
    this.frame.remove();
  }
}
