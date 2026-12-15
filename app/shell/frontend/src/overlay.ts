import { connect } from "./bridge.js";
import type { Workspace } from "./workspace.js";

const title = document.getElementById("stream")!;
const box = document.getElementById("lines")!;
let stream = 0;
let revision = -1;
function display(w: Workspace) {
  if (w.revision < revision) return;
  revision = w.revision;
  const o = w.overlay;
  if (stream !== o.stream) box.replaceChildren();
  stream = o.stream;
  if (!stream) return;
  title.textContent = o.name;
  const lines = o.lines?.slice(-2) ?? [];
  if (!lines.length) {
    const p = document.createElement("p");
    p.className = "wait";
    p.textContent = "等待下一句…";
    box.replaceChildren(p);
    return;
  }
  const nodes = lines.map((line,i) => {
    const key = JSON.stringify([line.role,line.id]);
    let p = Array.from(box.querySelectorAll("p")).find(node => node.dataset.key === key);
    if (!p) {
      p = document.createElement("p");
      p.dataset.key = key;
    }
    p.className = (i < lines.length-1 ? "older " : "") + (line.final ? "" : "preview");
    const speaker = document.createElement("span");
    speaker.className = "speaker";
    speaker.textContent = line.speaker ?? "";
    p.replaceChildren(...(line.speaker ? [speaker] : []), line.text);
    return p;
  });
  for (const child of Array.from(box.children)) {
    if (!nodes.includes(child as HTMLParagraphElement)) child.remove();
  }
  for (const p of nodes) if (p.parentElement !== box) box.append(p);
}
async function start() {
  const bridge = await connect();
  const close = () => bridge.call("dismissOverlay",{stream});
  document.getElementById("dismiss")!.onclick = close;
  window.onkeydown = e => { if (e.key === "Escape") void close(); };
  bridge.onEvent(e=>{if(e.name==="workspace")display(e.data as Workspace);});
  display(await bridge.call("workspace") as Workspace);
}
start().catch(()=>{title.textContent="无法连接字幕";});
