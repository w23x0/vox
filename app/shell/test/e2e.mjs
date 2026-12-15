// 两套外壳的端到端测试，只在 test/sandbox.sh 建的私有沙盒里跑（自己检查，不在沙盒外就拒绝运行）。
// 起无头 sway 当桌面、test/sni 当托盘面板，然后真的启动外壳、真的点托盘菜单和界面控件、真的关窗，看：
// 托盘注册、后台启动不开窗、托盘打开 / 退出、开机自启项的添加与取消、关窗后常驻、同一外壳和跨外壳的单实例唤起、
// 没有托盘时关窗即退出、被 SIGTERM / SIGKILL 后不留子进程。顺便记下启动时间和内存（PSS）。
// 语音输入：界面里用键盘启用全局热键（经假 portal 绑定）、关窗后按住热键说话（私有 PipeWire 里放正弦波）、
// 松开后经真的 Vox 核心送到假识别服务，看历史、剪贴板、误触和上游拒绝；托盘菜单开始 / 结束 / 取消 / 重新识别上一段（按状态灰掉）、
// 按一下开始再按一下结束、在私有 PipeWire 里换默认设备 / 选麦克风、边说边出字（假实时识别服务，托盘提示里的预览、
// 目标窗口只收到一次定稿全文）；「常驻」页的自检和测试识别通路（只调假服务）；重启后热键自动重新绑定。
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import readline from "node:readline";
import { setTimeout as delay } from "node:timers/promises";

if (!fs.existsSync("/lab/test/e2e.mjs") || process.env.HOME !== "/tmp/home") {
  console.error("只能在 test/sandbox.sh 建的沙盒里跑");
  process.exit(2);
}

const RUN = process.env.XDG_RUNTIME_DIR;
const AUTOSTART = `${process.env.XDG_CONFIG_HOME}/autostart/vox.desktop`;
const CONFIG = `${process.env.XDG_CONFIG_HOME}/vox`;
const HISTORY = `${process.env.XDG_DATA_HOME}/vox/dictation-history.jsonl`;
const ASR_ADDR = "127.0.0.1:18089";
const ASR_MODE = "/tmp/asr-mode";
const SHELLS = {
  wails: { cmd: "/lab/bin/vox-wails", args: [] },
  electron: { cmd: "/lab/node_modules/electron/dist/electron", args: ["/lab", "--disable-gpu"] },
};
const only = process.argv[2]; // 可选：只测一个外壳
const kinds = only ? [only] : ["wails", "electron"];
const results = [];
let failures = 0;

const now = () => performance.now();
const log = (...a) => console.log(...a);

async function waitFor(test, what, timeout = 15000) {
  const until = now() + timeout;
  for (;;) {
    const v = test();
    if (v) return v;
    if (now() > until) throw new Error("超时：" + what);
    await delay(25);
  }
}

function check(ok, what) {
  if (!ok) throw new Error("不符合预期：" + what);
}

// ---- 进程 ----
function procs() {
  const out = [];
  for (const id of fs.readdirSync("/proc")) {
    if (!/^\d+$/.test(id)) continue;
    try {
      const stat = fs.readFileSync(`/proc/${id}/stat`, "utf8");
      const rest = stat.slice(stat.lastIndexOf(")") + 2).split(" ");
      const cmdline = fs.readFileSync(`/proc/${id}/cmdline`, "utf8").replaceAll("\0", " ");
      out.push({ pid: +id, ppid: +rest[1], state: rest[0], comm: fs.readFileSync(`/proc/${id}/comm`, "utf8").trim(), cmdline });
    } catch {}
  }
  return out;
}
const isVox = (p) => p.state !== "Z" && /vox-wails|voxdesktop|vox-layer|electron|WebKit|crashpad/.test(p.comm + " " + p.cmdline.split(" ")[0]);
const voxProcs = () => procs().filter(isVox);
function tree(root) {
  const list = procs(), ids = new Set([root]);
  for (let changed = true; changed; ) {
    changed = false;
    for (const p of list) if (ids.has(p.ppid) && !ids.has(p.pid)) ids.add(p.pid), (changed = true);
  }
  return list.filter((p) => ids.has(p.pid));
}
function pss(root) {
  let total = 0;
  for (const p of tree(root)) {
    try {
      total += Number(fs.readFileSync(`/proc/${p.pid}/smaps_rollup`, "utf8").match(/^Pss:\s+(\d+)/m)[1]);
    } catch {}
  }
  return Math.round(total / 1024);
}

function launch(kind, extra = []) {
  const s = SHELLS[kind];
  const p = spawn(s.cmd, [...s.args, ...extra]);
  const out = [];
  const keep = (tag) => (line) => out.push(tag + line);
  readline.createInterface({ input: p.stdout }).on("line", keep(""));
  readline.createInterface({ input: p.stderr }).on("line", keep("! "));
  const exited = new Promise((resolve) => p.on("exit", (code, signal) => resolve(code ?? signal)));
  return {
    p,
    out,
    exited,
    alive: () => p.exitCode === null && p.signalCode === null,
    async exit(what, timeout = 10000) {
      return Promise.race([exited, delay(timeout).then(() => Promise.reject(new Error("超时：" + what)))]);
    },
  };
}

// ---- 桌面（sway）和托盘（sni） ----
let swaysock;
function windows(title = "Vox") {
  const t = JSON.parse(execFileSync("swaymsg", ["-s", swaysock, "-t", "get_tree", "-r"], { encoding: "utf8" }));
  const found = [];
  (function walk(n) {
    if (n.pid && n.name === title) found.push(n);
    for (const c of [...(n.nodes || []), ...(n.floating_nodes || [])]) walk(c);
  })(t);
  return found;
}
const closeWindow = () => execFileSync("swaymsg", ["-s", swaysock, '[title="^Vox$"] kill']);
let registered = 0;
function startWatcher() {
  const w = spawn("/lab/bin/sni", ["watch"]);
  readline.createInterface({ input: w.stdout }).on("line", (l) => l.startsWith("registered") && registered++);
  w.stderr.on("data", (d) => process.stderr.write("sni: " + d));
  return w;
}
const trayClick = (label) => execFileSync("/lab/bin/sni", ["click", label], { encoding: "utf8", stdio: ["ignore", "pipe", "inherit"] });
const trayTooltip = () => {
  try {
    return execFileSync("/lab/bin/sni", ["tooltip"], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim();
  } catch {
    return "";
  }
};
const trayEnabled = (label) => execFileSync("/lab/bin/sni", ["enabled", label], { encoding: "utf8" }).trim() === "true";

async function noLeftovers(what) {
  await waitFor(() => voxProcs().length === 0, what + "后没有残留进程（还在：" + voxProcs().map((p) => p.comm).join(",") + "）", 8000);
}

// ---- 场景 ----
async function withTray(kind, other) {
  const r = { kind };
  const before = registered;
  let t = now();
  const a = launch(kind, ["--background"]);
  try {
    await waitFor(() => registered > before, "托盘图标登记");
    r.trayMs = Math.round(now() - t);
    await delay(1000);
    check(windows().length === 0, "--background 且有托盘时不开窗口");
    r.trayPss = pss(a.p.pid);

    t = now();
    trayClick("打开 Vox");
    await waitFor(() => windows().length === 1, "托盘「打开 Vox」开出窗口");
    r.openMs = Math.round(now() - t);
    await delay(800);
    r.windowPss = pss(a.p.pid);

    // 在私有 sway 中用键盘操作：Tab 到页签、End 切到最后一页「常驻」、Tab 到它的第一个控件（自启复选框）、空格切换。
    const toggle = () => keys("Tab", "End", "Tab", "space");
    toggle();
    await waitFor(() => fs.existsSync(AUTOSTART), "界面打开开机自启", 3000);
    const entry = fs.readFileSync(AUTOSTART, "utf8");
    check(entry.includes(`X-Vox-Shell=${kind}`) && entry.includes(SHELLS[kind].cmd) && entry.includes("--background"), "自启项指向当前外壳：\n" + entry);

    closeWindow();
    await waitFor(() => windows().length === 0, "关窗");
    await delay(1500);
    check(a.alive(), "有托盘时关窗后进程还在");
    const children = tree(a.p.pid).filter((p) => /WebKitWebProces|--type=renderer/.test(p.comm + " " + p.cmdline));
    check(children.length === 0, "关窗后渲染进程已退出（还在：" + children.map((p) => p.pid).join(",") + "）");
    r.closedPss = pss(a.p.pid);

    for (const k of [kind, other]) {
      if (!k) continue;
      t = now();
      const b = launch(k);
      const code = await b.exit(`再次启动 ${k}`);
      check(code === 0, `再次启动的 ${k} 应当正常退出，实际 ${code}\n${b.out.join("\n")}`);
      await waitFor(() => windows().length === 1, `再次启动 ${k} 唤起常驻的窗口`);
      r[`raise_${k}Ms`] = Math.round(now() - t);
      check(windows()[0].pid === a.p.pid || tree(a.p.pid).some((p) => p.pid === windows()[0].pid), "唤起的是常驻的那个");
      if (k === kind) {
        // 新窗口要读回上一次的设置，按同一组按键应该关闭自启。
        await delay(800);
        toggle();
        await waitFor(() => !fs.existsSync(AUTOSTART), "界面关掉开机自启", 3000);
      }
      closeWindow();
      await waitFor(() => windows().length === 0, "关窗");
    }

    trayClick("退出");
    const code = await a.exit("托盘「退出」");
    check(code === 0, "托盘退出后退出码 0，实际 " + code);
    await noLeftovers("托盘退出");
    check(!fs.existsSync(`${RUN}/vox/desktop.sock`), "退出后单实例套接字已删除");
    log(`  ok  ${kind} 有托盘：登记托盘、后台启动不开窗、托盘打开、自启开 / 关、关窗常驻、单实例唤起、托盘退出`);
    results.push(r);
  } catch (e) {
    a.p.kill("SIGKILL");
    throw Object.assign(e, { out: a.out });
  }
}

async function withoutTray(kind) {
  const a = launch(kind, ["--background"]);
  try {
    await waitFor(() => windows().length === 1, "没有托盘时 --background 也开窗口");
    closeWindow();
    const code = await a.exit("没有托盘时关窗即退出");
    check(code === 0, "退出码 0，实际 " + code);
    await noLeftovers("关窗退出");

    for (const sig of ["SIGTERM", "SIGKILL"]) {
      const b = launch(kind);
      await waitFor(() => windows().length === 1, "开窗口");
      b.p.kill(sig);
      await b.exited;
      await noLeftovers(sig);
    }
    // 面板比 Vox 晚起（登录自启时常见）：面板出现后要补登记图标，之后关窗留在托盘。
    const c = launch(kind);
    await waitFor(() => windows().length === 1, "开窗口");
    const before = registered;
    const watcher = startWatcher();
    try {
      await waitFor(() => registered > before, "面板后出现时补登记托盘图标");
      await delay(500);
      closeWindow();
      await waitFor(() => windows().length === 0, "关窗");
      await delay(1000);
      check(c.alive(), "面板出现后关窗应当留在托盘");
      trayClick("退出");
      check((await c.exit("托盘「退出」")) === 0, "退出码 0");
      await noLeftovers("托盘退出");
    } finally {
      watcher.kill();
      c.p.kill("SIGKILL");
    }
    log(`  ok  ${kind} 无托盘：后台启动也开窗、关窗即退出；SIGTERM / SIGKILL 后无残留；面板后出现时补登记托盘`);
  } catch (e) {
    a.p.kill("SIGKILL");
    throw Object.assign(e, { out: a.out });
  }
}

function keys(...names) {
  const args = ["-s", "250"];
  for (const k of names) args.push("-k", k, "-s", "100");
  execFileSync("wtype", args);
}

// ---- 音频（私有 PipeWire）、假 portal、假识别服务 ----
const background = [];
function daemon(cmd, args) {
  const p = spawn(cmd, args, { stdio: ["ignore", "pipe", "pipe"] });
  let err = "";
  p.stderr.on("data", (d) => (err = (err + d).slice(-2000)));
  background.push(p);
  return Object.assign(p, { err: () => err });
}

function toneWav(seconds) {
  const rate = 16000, n = rate * seconds, b = Buffer.alloc(44 + n * 2);
  b.write("RIFF", 0); b.writeUInt32LE(36 + n * 2, 4); b.write("WAVEfmt ", 8); b.writeUInt32LE(16, 16);
  b.writeUInt16LE(1, 20); b.writeUInt16LE(1, 22); b.writeUInt32LE(rate, 24); b.writeUInt32LE(rate * 2, 28);
  b.writeUInt16LE(2, 32); b.writeUInt16LE(16, 34); b.write("data", 36); b.writeUInt32LE(n * 2, 40);
  for (let i = 0; i < n; i++) b.writeInt16LE(Math.round(9000 * Math.sin((2 * Math.PI * 440 * i) / rate)), 44 + i * 2);
  return b;
}

let playing = false;
async function startAudio() {
  daemon("pipewire", []);
  await waitFor(() => fs.existsSync(`${RUN}/pipewire-0`), "私有 PipeWire 启动");
  daemon("wireplumber", []);
  daemon("pipewire-pulse", []);
  await waitFor(() => fs.existsSync(`${RUN}/pulse/native`), "pipewire-pulse 启动");
  // 一个空设备 vt：往它里面放声音，它的 monitor 当「麦克风」（系统默认输入）。
  await waitFor(() => {
    try {
      execFileSync("pactl", ["load-module", "module-null-sink", "sink_name=vt"], { stdio: "ignore" });
      return true;
    } catch {
      return false;
    }
  }, "建空设备");
  await waitFor(() => {
    try {
      execFileSync("pactl", ["set-default-source", "vt.monitor"], { stdio: "ignore" });
      return execFileSync("pactl", ["get-default-source"], { encoding: "utf8" }).trim() === "vt.monitor";
    } catch {
      return false;
    }
  }, "默认输入设为 vt.monitor");
  fs.writeFileSync("/tmp/tone.wav", toneWav(30));
  playing = true;
  (function play() {
    if (!playing) return;
    const p = spawn("paplay", ["-d", "vt", "/tmp/tone.wav"], { stdio: "ignore" });
    background.push(p);
    p.on("exit", () => setTimeout(play, 10));
  })();
}

const asrLog = [];
async function startFakes() {
  fs.writeFileSync(ASR_MODE, "ok");
  const asr = daemon("/lab/bin/fake", ["asr", ASR_ADDR, ASR_MODE]);
  readline.createInterface({ input: asr.stdout }).on("line", (l) => asrLog.push(JSON.parse(l)));
  const portal = daemon("/lab/bin/fake", ["portal"]);
  let ready = false;
  readline.createInterface({ input: portal.stdout }).on("line", (l) => l === "ready" && (ready = true));
  await waitFor(() => ready, "假 portal 就绪\n" + portal.err());
}
const fake = (...args) => execFileSync("/lab/bin/fake", args, { encoding: "utf8" }).trim();
const binds = () => Number(fake("binds"));

function writeConfig() {
  fs.mkdirSync(CONFIG, { recursive: true, mode: 0o700 });
  const ch = { channels: [{ id: "sandbox", name: "沙盒百炼", driver: "dashscope", endpoint: `http://${ASR_ADDR}`, models: [{ id: "qwen-audio-3.1-asr-flash" }, { id: "qwen3-asr-flash-realtime" }] }] };
  fs.writeFileSync(`${CONFIG}/app-channels.json`, JSON.stringify(ch), { mode: 0o600 });
  fs.writeFileSync(`${CONFIG}/app-keys.json`, JSON.stringify({ sandbox: "sk-sandbox" }), { mode: 0o600 });
  const set = { model: "sandbox/qwen-audio-3.1-asr-flash", output: "paste", stripPunctuation: true, sentenceBreak: false, hotkey: false };
  fs.writeFileSync(`${CONFIG}/app-dictation.json`, JSON.stringify(set), { mode: 0o600 });
  fs.rmSync(HISTORY, { force: true });
}
const KEPT_DIR = () => `${process.env.XDG_DATA_HOME}/vox/kept-audio`;
const settings = () => JSON.parse(fs.readFileSync(`${CONFIG}/app-dictation.json`, "utf8"));
// 核心每段录音前都重读设置文件，改文件等于在界面里改（界面写的也是这个文件）。
const setSettings = (patch) => fs.writeFileSync(`${CONFIG}/app-dictation.json`, JSON.stringify({ ...settings(), ...patch }), { mode: 0o600 });
const pactl = (...args) => execFileSync("pactl", args, { encoding: "utf8" }).trim();
const history = () => (fs.existsSync(HISTORY) ? fs.readFileSync(HISTORY, "utf8").trim().split("\n").filter(Boolean).map((l) => JSON.parse(l)) : []);

async function say(ms) {
  fake("press", "dictate");
  await delay(ms);
  fake("release", "dictate");
}

async function dictation(kind) {
  writeConfig();
  const before = registered;
  const a = launch(kind);
  let b;
  try {
    await waitFor(() => windows().length === 1 && registered > before, "开窗口、登记托盘");
    await delay(1000);
    // 键盘：Tab 到页签（停在「语音输入」）、Tab 到第一个控件（全局热键开关）、空格启用。
    const b0 = binds();
    keys("Tab", "Tab", "space");
    await waitFor(() => binds() > b0 && settings().hotkey === true, "界面启用全局热键（经 portal 绑定、记进设置）", 8000);

    closeWindow();
    await waitFor(() => windows().length === 0, "关窗");
    await delay(800);
    check(a.alive(), "关窗后还在托盘");

    // 用独立应用接收粘贴。剪贴板有文字、wtype 返回成功都不能证明文字进入了目标窗口。
    const target = daemon("zenity", ["--entry", "--title=PasteTarget", "--text=Vox"]);
    let received = "";
    target.stdout.setEncoding("utf8").on("data", (text) => (received += text));
    await waitFor(() => windows("PasteTarget").some((w) => w.focused), "粘贴目标获得焦点");
    const n0 = asrLog.length;
    await say(1500);
    await waitFor(() => history().length === 1, "识别结果记进历史", 15000);
    let e = history()[0];
    check(e.text === "沙盒里的一句话" && e.delivery === "已粘贴（wtype）" && !e.error && e.durationMs >= 1200, "历史：" + JSON.stringify(e));
    await waitFor(() => asrLog.length > n0, "收到识别服务的请求记录");
    const req = asrLog[n0];
    check(asrLog.length === n0 + 1 && req.auth && req.rate === 16000 && req.peak > 3000 && req.bytes >= 16000 * 2 * 1.2 && req.model === "qwen-audio-3.1-asr-flash",
      "识别服务收到的录音：" + JSON.stringify(req));
    const clip = execFileSync("wl-paste", ["-n"], { encoding: "utf8" });
    check(clip === "沙盒里的一句话", "剪贴板：" + JSON.stringify(clip));
    keys("Return");
    await waitFor(() => received.endsWith("\n") || target.exitCode !== null, "提交输入框");
    check(received === clip + "\n", "目标窗口实际收到：" + JSON.stringify(received) + target.err());

    // 按一下就松：当误触，不送去识别。
    await say(60);
    await delay(1500);
    check(asrLog.length === n0 + 1 && history().length === 1, "误触不该识别");

    // 识别服务不认密钥：如实记失败。打开了「保留录音」：这段录音存在私有目录里（0700 / 0600），内容就是送去识别的那段。
    setSettings({ keepAudio: true });
    // 让窗口在保留第一段录音之前就开着，验证保留成功后界面立即提供重试按钮。
    trayClick("打开 Vox");
    await waitFor(() => windows().some((w) => w.focused), "打开语音输入页");
    await delay(900);
    fs.writeFileSync(ASR_MODE, "deny");
    const a2 = asrLog.length;
    await say(800);
    await waitFor(() => history().length === 2, "失败也记进历史", 15000);
    e = history()[1];
    check(!e.text && /不认这把密钥/.test(e.error ?? ""), "失败记录：" + JSON.stringify(e));
    const kept = `${process.env.XDG_DATA_HOME}/vox/kept-audio/last-recording.wav`;
    check(fs.existsSync(kept) && (fs.statSync(kept).mode & 0o777) === 0o600 && (fs.statSync(KEPT_DIR()).mode & 0o777) === 0o700,
      "保留的录音应当在私有目录、权限 600");
    // 保留的是原始录音；送去识别的是整理过（调音量、裁首尾静音）的，裁掉的只会是首尾的静音。
    // 历史由独立进程写入，在 Node 读到模拟服务的 stdout 前就可能出现。
    await waitFor(() => asrLog.length > a2, "收到失败请求的音频记录");
    check(fs.statSync(kept).size >= 44 + asrLog[a2].bytes && fs.statSync(kept).size <= 44 + asrLog[a2].bytes + 16000 * 2 * 0.5, "保留的就是送去识别的那段");
    fs.writeFileSync(ASR_MODE, "ok");
    // 页签 → 热键 → 用法 → 更改按键 → 开始录音 → 失败结果的「换好设置后重新识别」
    keys("Tab", "Tab", "Tab", "Tab", "Tab", "Tab", "Return");
    await waitFor(() => history().length === 3, "失败后用界面重新识别上一段", 5000);
    const retry = history()[2];
    check(retry.retry && retry.text === "沙盒里的一句话" && /已复制/.test(retry.delivery) && !/已粘贴/.test(retry.delivery)
      && asrLog.length === a2 + 2 && asrLog[a2 + 1].bytes === asrLog[a2].bytes && asrLog[a2 + 1].peak === asrLog[a2].peak,
      "界面重试应只复制一次、送出的和第一次一样（不叠加增益）：" + JSON.stringify(retry));
    // 托盘「重新识别上一段」：同一条规则，结果只复制不粘贴。
    await waitFor(() => trayEnabled("重新识别上一段"), "有保留的录音时托盘能重新识别", 3000);
    trayClick("重新识别上一段");
    await waitFor(() => history().length === 4, "托盘重新识别上一段", 5000);
    const retry2 = history()[3];
    check(retry2.retry && retry2.text === "沙盒里的一句话" && /已复制/.test(retry2.delivery) && !/已粘贴/.test(retry2.delivery)
      && asrLog.length === a2 + 3 && asrLog[a2 + 2].bytes === asrLog[a2].bytes, "托盘重试：" + JSON.stringify(retry2));
    await waitFor(() => trayEnabled("重新识别上一段"), "识别完托盘又能重新识别", 3000);
    closeWindow();
    await waitFor(() => windows().length === 0, "重试后关窗");
    await delay(500);
    trayClick("打开 Vox");
    await waitFor(() => windows().some((w) => w.focused), "再次打开语音输入页");
    await delay(900);
    // 从新窗口反向依次到「清除保留的录音」「重新识别」「保留最近一段录音」，取消勾选。
    execFileSync("wtype", ["-M", "shift", "-k", "Tab", "-k", "Tab", "-k", "Tab", "-m", "shift", "-s", "100", "-k", "space"]);
    await waitFor(() => !settings().keepAudio && !fs.existsSync(kept), "界面关闭保留录音并删除文件", 4000);
    await waitFor(() => !trayEnabled("重新识别上一段"), "关闭保留后托盘不能重新识别", 3000);
    closeWindow();
    await waitFor(() => windows().length === 0, "关闭保留后关窗");

    // 托盘菜单（窗口关着）：开始 / 结束 / 取消按状态灰掉。
    check(trayEnabled("开始录音") && !trayEnabled("结束并识别") && !trayEnabled("取消录音和识别") && !trayEnabled("重新识别上一段"), "空闲时托盘只能开始录音");
    let n = history().length, a0 = asrLog.length;
    trayClick("开始录音");
    await waitFor(() => trayEnabled("结束并识别") && !trayEnabled("开始录音"), "托盘开始录音后能结束");
    await delay(800);
    trayClick("结束并识别");
    await waitFor(() => history().length === n + 1, "托盘录音记进历史", 15000);
    check(history()[n].text === "沙盒里的一句话" && asrLog.length === a0 + 1, "托盘录音：" + JSON.stringify(history()[n]));
    await waitFor(() => !trayEnabled("取消录音和识别"), "识别完回到空闲");
    trayClick("开始录音");
    await waitFor(() => trayEnabled("取消录音和识别"), "录音中能取消");
    await delay(600);
    trayClick("取消录音和识别");
    await waitFor(() => trayEnabled("开始录音") && !trayEnabled("取消录音和识别"), "取消后回到空闲");
    await delay(1000);
    check(history().length === n + 1 && asrLog.length === a0 + 1, "取消的录音不识别、不记历史");

    // 按一下开始、再按一下结束：松开不结束。
    setSettings({ hotkeyMode: "toggle" });
    fake("press", "dictate");
    fake("release", "dictate");
    await delay(1000);
    check(trayEnabled("结束并识别") && history().length === n + 1, "toggle：松开后还在录");
    fake("press", "dictate");
    fake("release", "dictate");
    await waitFor(() => history().length === n + 2, "toggle：再按一下结束并识别", 15000);
    check(history()[n + 1].text === "沙盒里的一句话" && history()[n + 1].durationMs >= 900, "toggle 录音：" + JSON.stringify(history()[n + 1]));
    setSettings({ hotkeyMode: "hold" });

    // 选麦克风（真的私有 PipeWire）：系统默认换成没声音的设备，跟着默认走就录不到声音、不送识别；
    // 在设置里选一个有声音的输入设备（vt.monitor 上的 remap 源：monitor 本身不算麦克风，Vox 不列它）就能识别。
    const sources = () => pactl("list", "short", "sources").split("\n").map((l) => l.split("\t")[1]);
    if (!pactl("list", "short", "sinks").split("\n").some((l) => l.split("\t")[1] === "quiet")) {
      pactl("load-module", "module-null-sink", "sink_name=quiet");
    }
    if (!sources().includes("sandbox_mic")) {
      pactl("load-module", "module-remap-source", "master=vt.monitor", "source_name=sandbox_mic", "source_properties=device.description=SandboxMic");
      await waitFor(() => sources().includes("sandbox_mic"), "建 remap 输入设备");
    }
    pactl("set-default-source", "quiet.monitor");
    try {
      const a1 = asrLog.length;
      await say(800);
      await delay(1500);
      check(history().length === n + 2 && asrLog.length === a1, "默认设备没声音时不该送识别");
      setSettings({ microphone: "sandbox_mic" });
      await say(800);
      await waitFor(() => history().length === n + 3, "选了有声音的麦克风后识别", 15000);
      check(asrLog.length === a1 + 1 && asrLog[a1].peak > 3000, "选的设备录到了声音：" + JSON.stringify(asrLog[a1]));
      // 选的设备不在了：不悄悄改录默认设备，不送识别。
      setSettings({ microphone: "gone_mic" });
      await say(800);
      await delay(1500);
      check(history().length === n + 3 && asrLog.length === a1 + 1, "选的设备不在时不该录别的设备去识别");

      // 静音自动结束。先让 quiet.monitor 安静超过设定时长，再播放一秒声音和两秒静音。
      setSettings({ microphone: "", hotkeyMode: "toggle", silenceStopMs: 1000, output: "history" });
      const sample = toneWav(3);
      sample.fill(0, 44 + 16000 * 2);
      fs.writeFileSync("/tmp/speech-pause.wav", sample);
      await say(60);
      await waitFor(() => trayEnabled("结束并识别"), "开启静音自动结束");
      await delay(1200);
      check(trayEnabled("结束并识别"), "开口前静音不能结束录音");
      const speech = daemon("paplay", ["-d", "quiet", "/tmp/speech-pause.wav"]);
      await waitFor(() => history().length === n + 4, "说完后自动结束，交付一次", 7000);
      const end = history()[n + 3];
      check(/静音 1.0 秒，自动结束/.test(end.delivery) && asrLog.length === a1 + 2
        && asrLog[a1 + 1].bytes < 16000 * 2 * 2, "自动结束并裁剪多余静音：" + JSON.stringify(end));
      await say(60);
      await waitFor(() => trayEnabled("结束并识别"), "自动结束后马上按热键能开新的一段", 2500);
      trayClick("取消录音和识别");
      await waitFor(() => !trayEnabled("取消录音和识别"), "取消新一段");
      await waitFor(() => speech.exitCode === 0, "播放合成语音结束");
    } finally {
      pactl("set-default-source", "vt.monitor");
      setSettings({ microphone: "", hotkeyMode: "hold", silenceStopMs: 0, output: "paste" });
    }

    // 边说边出字（假的实时识别服务）：按住时托盘提示里出预览；松开后只把定稿全文粘进独立的输入框一次。
    setSettings({ model: "sandbox/qwen3-asr-flash-realtime" });
    try {
      const target2 = daemon("zenity", ["--entry", "--title=PasteTarget", "--text=Vox"]);
      let got = "";
      target2.stdout.setEncoding("utf8").on("data", (text) => (got += text));
      await waitFor(() => windows("PasteTarget").some((w) => w.focused), "粘贴目标获得焦点");
      const a3 = asrLog.length, h3 = history().length;
      fake("press", "dictate");
      await waitFor(() => /沙盒里/.test(trayTooltip()), "托盘提示里出现实时预览", 8000);
      check(history().length === h3, "预览阶段不该出结果");
      await delay(1000);
      fake("release", "dictate");
      await waitFor(() => history().length === h3 + 1, "实时识别结果记进历史", 15000);
      const re = history()[h3];
      check(re.text === "沙盒里的一句话" && re.realtime && re.delivery === "已粘贴（wtype）", "实时识别历史：" + JSON.stringify(re));
      await waitFor(() => asrLog.length > a3, "实时识别连接结束");
      const rt = asrLog[a3];
      check(asrLog.length === a3 + 1 && rt.realtime && rt.auth && rt.closed === "finished" && rt.partials >= 3 && rt.peak > 3000 && rt.bytes >= re.durationMs * 32 * 0.8,
        "实时识别服务收到的：" + JSON.stringify(rt));
      keys("Return");
      await waitFor(() => got.endsWith("\n") || target2.exitCode !== null, "提交输入框");
      check(got === "沙盒里的一句话\n", "目标窗口只该收到一次定稿全文：" + JSON.stringify(got));
    } finally {
      setSettings({ model: "sandbox/qwen-audio-3.1-asr-flash" });
    }

    // 自检（「常驻」页）：「检查」不调识别服务；点「测试识别通路」才发一次合成测试音（假服务），不记历史、不碰剪贴板。
    trayClick("打开 Vox");
    await waitFor(() => windows().some((w) => w.focused), "打开窗口做自检");
    await delay(900);
    const a4 = asrLog.length, h4 = history().length, clip4 = execFileSync("wl-paste", ["-n"], { encoding: "utf8" });
    keys("Tab", "End", "Tab", "Tab", "Return"); // 页签 → 「常驻」 → 自启 → 「检查」
    await delay(1200);
    check(asrLog.length === a4, "「检查」不该调用识别服务");
    keys("Tab", "Return"); // 「测试识别通路」
    await waitFor(() => asrLog.length === a4 + 1, "测试识别通路调用一次假识别服务", 8000);
    await delay(500);
    check(asrLog[a4].model === "qwen-audio-3.1-asr-flash" && asrLog[a4].bytes === 16000 * 2 && history().length === h4
      && execFileSync("wl-paste", ["-n"], { encoding: "utf8" }) === clip4, "测试识别通路：" + JSON.stringify(asrLog[a4]));
    closeWindow();
    await waitFor(() => windows().length === 0, "自检后关窗");

    trayClick("退出");
    check((await a.exit("托盘退出")) === 0, "退出码 0");
    await noLeftovers("托盘退出");

    // 重启（开机自启那样 --background）：热键自动重新绑定，不开窗口也能用。
    const b1 = binds();
    const r = registered;
    b = launch(kind, ["--background"]);
    await waitFor(() => registered > r && binds() > b1, "重启后自动重新绑定热键");
    check(windows().length === 0, "--background 不开窗口");
    const n1 = history().length;
    await say(800);
    await waitFor(() => history().length === n1 + 1, "重启后热键说话", 15000);
    check(history()[n1].text === "沙盒里的一句话", "重启后：" + JSON.stringify(history()[n1]));
    trayClick("退出");
    check((await b.exit("托盘退出")) === 0, "退出码 0");
    await noLeftovers("托盘退出");
    log(`  ok  ${kind} 语音输入：界面启用热键、关窗后按住说话 → 识别 → 粘贴 / 剪贴板 / 历史、误触、上游拒绝、托盘开始 / 结束 / 取消 / 重新识别上一段、按一下开始再按一下结束、选麦克风、边说边出字（托盘预览、只粘一次）、自检和测试识别通路、重启后自动绑定`);
  } catch (e) {
    a.p.kill("SIGKILL");
    b?.p.kill("SIGKILL");
    throw Object.assign(e, { out: [...a.out, ...(b?.out ?? [])] });
  }
}

// 不给测试暴露桌面脚本执行入口。用户从主页面打开便笺独立窗口，
// 选择本次来源，在另外安装的纯页面插件中打开穿透层。
async function plugins(kind) {
  const file = `${CONFIG}/app-plugins.json`;
  const settings = id => fs.existsSync(file) && JSON.parse(fs.readFileSync(file, "utf8")).plugins[id];
  const layer = () => procs().some(p => p.state !== "Z" && p.comm === "vox-layer");
  const book = () => windows("字幕便笺 · 便笺");
  const back = n => execFileSync("wtype",["-s","200","-M","shift",
    ...Array.from({length:n},()=>["-k","Tab","-s","120"]).flat(),"-m","shift"]);
  const before = registered;
  const a = launch(kind);
  try {
    await waitFor(() => windows().length === 1 && registered > before, "启动插件页面");
    await delay(1000);
    keys("Tab","End","Left","Tab","Tab","Tab","Tab","Return");
    await waitFor(() => settings("vox.notebook") && !settings("vox.notebook").enabled, "安装后未自动运行");
    keys("Tab","Return");
    await waitFor(() => settings("vox.notebook")?.enabled && procs().some(p => p.cmdline.includes("/vox.notebook/notebook.py")), "启用独立插件");
    await delay(600);
    keys("Tab","Return");
    await waitFor(() => book()[0]?.focused, "便笺独立窗口");
    await delay(500);
    keys("Tab","Tab");
    execFileSync("wtype", ["-d","55","First", "-s","150","-k","Return","-s","250","Second","-s","150","-k","Return"]);
    execFileSync("swaymsg",["-s",swaysock,'[title="^Vox$"] focus']);
    await waitFor(()=>windows()[0]?.focused,"主窗口重新获得焦点");
    back(2);
    keys("Return");
    keys("Tab","Tab","Tab","Tab","Tab","Return");
    await waitFor(() => !!settings("vox.subtitles"),"安装单独的显示插件");
    keys("Tab","Return");
    await waitFor(() => settings("vox.subtitles")?.enabled, "启动纯页面插件");
    check(!layer(),"启用没有自动悬浮");
    keys("Tab","Tab","Tab","space");
    back(1);
    keys("Return");
    await waitFor(layer,"打开原生悬浮层");
    await delay(900);
    check(layer() && windows()[0]?.focused && book().length===1, "悬浮层不抢焦点");
    trayClick("隐藏所有悬浮层");
    await waitFor(() => !layer(),"托盘隐藏悬浮层");
    check(book().length===1,"隐藏悬浮层不关便笺");
    keys("Return");
    await waitFor(layer,"重新打开悬浮层");
    back(2);
    keys("Return");
    await waitFor(()=>!settings("vox.subtitles")?.enabled && !layer(),"停用显示插件时释放悬浮层");
    check(book().length===1,"停用显示插件保留独立窗口");
    trayClick("退出");
    check((await a.exit("退出插件页")) === 0, "退出码 0");
    await noLeftovers("关闭插件页");
    await waitFor(() => !procs().some(p=>p.state!=="Z" && p.cmdline.includes("/vox.notebook/notebook.py")),"独立进程随宿主退出");
    log(`  ok  ${kind} 插件：便笺独立页面、显示插件、悬浮层不抢焦点、托盘隐藏和停用清理`);
  } catch(e) {
    a.p.kill("SIGKILL");
    throw Object.assign(e,{out:a.out});
  } finally {
    fs.rmSync(file,{force:true});
    fs.rmSync(`${CONFIG}/plugins`,{force:true,recursive:true});
  }
}

async function step(name, fn) {
  try {
    await fn();
  } catch (e) {
    failures++;
    console.error(`  FAIL ${name}：${e.message}`);
    if (e.out?.length) console.error("  外壳输出：\n    " + e.out.slice(-30).join("\n    "));
    for (const p of voxProcs()) {
      try {
        process.kill(p.pid, "SIGKILL");
      } catch {}
    }
    await delay(500);
  }
}

async function main() {
  const sway = spawn("sway", ["-c", "/lab/test/sway.conf"], { stdio: ["ignore", "ignore", "pipe"] });
  let swayErr = "";
  sway.stderr.on("data", (d) => (swayErr += d));
  try {
    await waitFor(() => fs.readdirSync(RUN).find((s) => /^wayland-\d+$/.test(s)), "sway 启动");
  } catch (e) {
    console.error(swayErr.slice(-2000));
    throw e;
  }
  process.env.WAYLAND_DISPLAY = fs.readdirSync(RUN).find((s) => /^wayland-\d+$/.test(s));
  swaysock = await waitFor(() => fs.readdirSync(RUN).find((s) => /^sway-ipc\..*\.sock$/.test(s)), "sway IPC");
  swaysock = `${RUN}/${swaysock}`;

  const watcher = startWatcher();
  await delay(300);
  // 无头 sway 默认没有键盘。每个外壳单独接入虚拟键盘，避免上一次输入的键盘状态影响下一组。
  function hasKeyboard() {
    const seats = JSON.parse(execFileSync("swaymsg", ["-s", swaysock, "-t", "get_seats", "-r"], { encoding: "utf8" }));
    return seats.some((seat) => seat.devices.some((device) => device.type === "keyboard"));
  }
  for (const k of kinds) {
    const keyboard = spawn("wtype", ["-s", "120000"]);
    try {
      await waitFor(hasKeyboard, "虚拟键盘就绪");
      await step(`${k} 有托盘`, () => withTray(k, kinds.find((o) => o !== k)));
    } finally {
      keyboard.kill();
      await waitFor(() => !hasKeyboard(), "虚拟键盘移除");
    }
  }
  watcher.kill();
  await delay(500);
  for (const k of kinds) await step(`${k} 无托盘`, () => withoutTray(k));
  await step("不改配置", async () => {
    // 普通运行不该往配置目录写东西：只允许留下（已经清空的）autostart 目录。
    const dir = process.env.XDG_CONFIG_HOME;
    const left = fs.existsSync(dir) ? fs.readdirSync(dir, { recursive: true }).filter((f) => f !== "autostart") : [];
    check(left.length === 0, "配置目录里多了：" + left.join(", "));
    log("  ok  配置目录除了自启项（已删）外没有写入任何东西");
  });

  // 语音输入（会写配置，放在「不改配置」之后）。
  const watcher2 = startWatcher();
  await startAudio();
  await startFakes();
  for (const k of kinds) {
    // 插件页会用 wtype 输入文字，留下的虚拟键盘状态可使下一次启动的
    // Electron 在创建窗口前崩溃。与上面的外壳用例一样，每组使用独立键盘。
    for (const [name, run] of [["插件",plugins], ["语音输入",dictation]]) {
      const keyboard = spawn("wtype", ["-s", "120000"]);
      try {
        await waitFor(hasKeyboard, "虚拟键盘就绪");
        await step(`${k} ${name}`, () => run(k));
      } finally {
        keyboard.kill();
        await waitFor(() => !hasKeyboard(), "虚拟键盘移除");
      }
    }
  }
  watcher2.kill();
  playing = false;
  for (const p of background) p.kill();

  log("\n启动到托盘登记 / 托盘点开到出窗口 / 唤起（毫秒）；只有托盘 / 开着窗口 / 关窗后的内存（PSS，MiB）");
  for (const r of results) log("  " + JSON.stringify(r));
  sway.kill();
  if (failures) throw new Error(`${failures} 组失败`);
  log("\n全部通过");
}

main().then(
  () => process.exit(0),
  (e) => {
    console.error(e.message);
    process.exit(1);
  },
);
