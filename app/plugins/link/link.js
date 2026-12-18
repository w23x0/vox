const status = document.querySelector("strong");
const connect = document.getElementById("switch");
const retry = document.getElementById("retry");
const rows = document.querySelector("section");
const phases = { idle: "未连接", connecting: "连接中", connected: "已连接", error: "连接不可用" };
const kinds = { voice: "声音", captions: "字幕", text: "文字", image: "图片" };
const label = (tag, text) => {
  const el = document.createElement(tag);
  el.textContent = text;
  return el;
};

window.vox.onUpdate(({ value }) => {
  if (!value) return;
  const { phase, transfers = [] } = value;
  status.textContent = phases[phase];
  status.dataset.phase = phase;
  document.getElementById("message").textContent = value.message || "";
  connect.hidden = phase === "error" || phase === "connecting";
  connect.textContent = phase === "idle" ? "连接服务" : "断开";
  connect.onclick = () => window.vox.send(phase === "idle" ? "connect" : "disconnect");
  retry.hidden = !transfers.some(flow => !flow.sending && !flow.active);
  retry.onclick = () => window.vox.send("retry");
  document.getElementById("endpoint").replaceChildren(
    ...(value.identity ? [label("small", "本机 ID"), label("code", value.identity)] :
      value.server ? [label("code", value.server)] : []));
  rows.replaceChildren();
  for (const flow of transfers) {
    const row = document.createElement("details");
    const summary = label("summary", "");
    const direction = flow.sending ? "提供" : "接收";
    const state = flow.sending ? (flow.active ? "已协商" : "等待请求") : (flow.active ? "接收中" : "等待来源");
    summary.append(label("span", [direction, kinds[flow.kind], flow.language, flow.track].filter(Boolean).join(" · ")), label("small", state));
    row.append(summary, label("code", flow.peer));
    rows.append(row);
  }
});
