import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

export type VoxdEvent = { event: string; data?: unknown };

// 与 app/desktop/instance_unix.go 的 RuntimeDir 保持一致。
export function runtimeDir(): string {
  const xdg = process.env.XDG_RUNTIME_DIR;
  if (xdg) return path.join(xdg, "vox");
  return path.join(os.tmpdir(), `vox-${typeof process.getuid === "function" ? process.getuid() : 0}`);
}

function socketPath(): string {
  return path.join(runtimeDir(), "desktop.sock");
}

function notRunning(err: NodeJS.ErrnoException): boolean {
  return err.code === "ENOENT" || err.code === "ECONNREFUSED";
}

// 起不来的原因。为空表示没试过，或者已经启动。
let startProblem = "";

function friendlyConnectionError(err: NodeJS.ErrnoException): Error {
  if (notRunning(err)) {
    return new Error(startProblem || "Vox 后台没有在运行");
  }
  return new Error(err.message || String(err));
}

function parseLine(raw: string): unknown | undefined {
  const text = raw.trim();
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

// 打包后和窗口放在一起；开发时用 app/build.sh 编出来的；都没有就找系统里装的。
function voxdProgram(): string {
  const bundled = [path.join(process.resourcesPath ?? "", "voxd"), path.join(__dirname, "..", "..", "bin", "voxd")];
  return bundled.find((file) => existsSync(file)) ?? "voxd";
}

// 打开窗口时后台没在运行就启动它。它独立于窗口，关窗后继续运行。
// 只在打开时和用户要求时启动：断开可能是用户自己停的，不替用户再开。
export function ensureVoxd(): Promise<void> {
  return new Promise((resolve) => {
    if (process.platform === "win32") {
      resolve();
      return;
    }
    const probe = net.createConnection({ path: socketPath() });
    probe.on("connect", () => {
      probe.destroy();
      resolve();
    });
    probe.on("error", (err: NodeJS.ErrnoException) => {
      if (!notRunning(err)) {
        resolve();
        return;
      }
      const child = spawn(voxdProgram(), ["--background"], { cwd: os.homedir(), detached: true, stdio: "ignore" });
      child.on("spawn", () => {
        child.unref();
        resolve();
      });
      child.on("error", (reason: NodeJS.ErrnoException) => {
        startProblem = reason.code === "ENOENT" ? "找不到 Vox 后台程序，请重新安装" : `Vox 后台启动失败：${reason.message}`;
        resolve();
      });
      child.on("exit", (code) => {
        if (code) startProblem = "Vox 后台启动后就退出了，请在终端运行 voxd 查看原因";
      });
    });
  });
}

// 一次请求一个连接，一行请求、一行回复；与 desktop.Request 一致。
export function callVoxd(method: string, params?: unknown): Promise<unknown> {
  return new Promise((resolve, reject) => {
    if (process.platform === "win32") {
      reject(new Error("当前平台还没有接入本机后台服务"));
      return;
    }
    let settled = false;
    let buffer = "";
    const finish = (err: Error | null, value?: unknown) => {
      if (settled) return;
      settled = true;
      socket.destroy();
      if (err) reject(err);
      else resolve(value);
    };
    const socket = net.createConnection({ path: socketPath() });
    socket.setEncoding("utf8");
    socket.setTimeout(0);
    socket.on("connect", () => {
      const request = {
        method,
        params: params === undefined ? {} : params,
      };
      socket.write(`${JSON.stringify(request)}\n`, (err) => {
        if (err) finish(friendlyConnectionError(err as NodeJS.ErrnoException));
      });
    });
    socket.on("data", (chunk) => {
      buffer += chunk;
      const newline = buffer.indexOf("\n");
      if (newline < 0) return;
      const line = buffer.slice(0, newline);
      buffer = buffer.slice(newline + 1);
      const parsed = parseLine(line) as { result?: unknown; error?: string } | undefined;
      if (!parsed) {
        finish(new Error("后台服务的回复无法解析"));
        return;
      }
      if (typeof parsed.error === "string" && parsed.error !== "") {
        finish(new Error(parsed.error));
        return;
      }
      finish(null, parsed.result ?? null);
    });
    socket.on("error", (err) => {
      finish(friendlyConnectionError(err as NodeJS.ErrnoException));
    });
    socket.on("close", () => {
      if (!settled) finish(new Error("后台服务没有给出结果，可能已经退出"));
    });
  });
}

// events 连接常开：先收 ready，再逐行收事件。断线后自动重连，窗口关掉即停。
export class VoxdEvents {
  private socket: net.Socket | null = null;
  private timer: NodeJS.Timeout | null = null;
  private buffer = "";
  private stopped = true;
  private lastError = "";

  constructor(private readonly onEvent: (event: VoxdEvent) => void) {}

  get connected(): boolean {
    return this.socket !== null && !this.socket.destroyed && !this.stopped;
  }

  start(): void {
    if (!this.stopped) return;
    this.stopped = false;
    this.connect();
  }

  stop(): void {
    this.stopped = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
    this.socket?.destroy();
    this.socket = null;
  }

  private connect(): void {
    if (this.stopped) return;
    this.buffer = "";
    this.lastError = "";
    if (process.platform === "win32") {
      this.onEvent({ event: "__disconnect", data: { message: "当前平台还没有接入本机后台服务" } });
      return;
    }
    const socket = net.createConnection({ path: socketPath() });
    this.socket = socket;
    socket.setEncoding("utf8");
    socket.on("connect", () => {
      socket.write(`${JSON.stringify({ method: "events" })}\n`);
    });
    socket.on("data", (chunk) => {
      this.buffer += chunk;
      let newline = this.buffer.indexOf("\n");
      while (newline >= 0) {
        const line = this.buffer.slice(0, newline);
        this.buffer = this.buffer.slice(newline + 1);
        newline = this.buffer.indexOf("\n");
        const parsed = parseLine(line) as VoxdEvent | undefined;
        if (!parsed || typeof parsed.event !== "string") continue;
        this.onEvent({ event: parsed.event, data: parsed.data ?? null });
      }
    });
    socket.on("error", (err) => {
      const friendly = friendlyConnectionError(err as NodeJS.ErrnoException);
      this.lastError = friendly.message;
    });
    socket.on("close", () => {
      if (this.socket !== socket) return;
      this.socket = null;
      if (this.stopped) return;
      this.onEvent({
        event: "__disconnect",
        data: { message: this.lastError || "后台连接已断开" },
      });
      this.timer = setTimeout(() => {
        this.timer = null;
        this.connect();
      }, 1000);
    });
  }
}
