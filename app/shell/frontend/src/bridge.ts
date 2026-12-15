// 主窗口和独立插件页共用外壳连接。页面只订阅需要的事件，不轮询桌面状态。
interface CoreEvent {
  name: "workspace" | "listening" | "dictation" | "changed" | "history";
  data: unknown;
}

export interface Bridge {
  call(method: string, params?: unknown): Promise<unknown>;
  onEvent(cb: (ev: CoreEvent) => void): void;
}

export async function connect(): Promise<Bridge> {
  const electron = (window as unknown as { voxElectron?: Bridge }).voxElectron;
  if (electron) return electron;
  const url = "/wails/runtime.js"; // 写成变量，TypeScript 不去解析这个运行时才有的模块
  const rt = await import(url);
  return {
    call: (method, params) => rt.Call.ByName("main.Bridge.Call", method, params ?? {}),
    onEvent: (cb) => rt.Events.On("vox", (ev: { data: CoreEvent }) => cb(ev.data)),
  };
}
