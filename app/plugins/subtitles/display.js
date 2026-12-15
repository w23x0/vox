// 每一路有各自的句子编号和说话人。迟到的定稿仍落在它原来的位置。
const board = document.querySelector("main");
const empty = document.getElementById("empty");
const layer = window.vox.mode === "overlay";
const stamps = new Map();
let timer;
let data;

function limit(number, min, max, fallback) {
  return Number.isFinite(+number) && number !== "" ? Math.min(max, Math.max(min, +number)) : fallback;
}

function piece(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  node.dir = "auto";
  return node;
}

function paint() {
  clearTimeout(timer);
  const { streams, settings } = data;
  const size = limit(settings.size, 16, 54, 30);
  const life = limit(settings.seconds, 0, 600, 8) * 1000;
  const now = performance.now();
  const seen = new Set();
  let next = Infinity;
  board.style.setProperty("--size", size + "px");
  board.style.setProperty("--shade", limit(settings.opacity, 0, 100, 78) / 100);
  const entries = [];
  for (const stream of streams) {
    for (const { value, order } of stream.samples) {
      const c = stream.kind === "text" ? { text: value, final: true } : value;
      if (!c.text.trim()) continue;
      const old = stamps.get(order);
      if (!old || old.text !== c.text || old.final !== c.final) stamps.set(order, { time: now, text: c.text, final: c.final });
      seen.add(order);
      const expires = stamps.get(order).time + life;
      if (life && layer && c.final) {
        if (expires <= now) continue;
        next = Math.min(next, expires);
      }
      const speaker = c.speaker || stream.speaker || (streams.length > 1 ?
        (stream.source && stream.source !== "desktop" ? stream.source.slice(0, 10) : "来源 " + stream.id) : "");
      entries.push({ c, order, speaker, stream });
    }
  }
  for (const order of stamps.keys()) if (!seen.has(order)) stamps.delete(order);
  entries.sort((a, b) => a.order - b.order);
  board.replaceChildren();
  const recent = layer ? entries.slice(-2) : entries;
  for (const { c, speaker, stream } of recent) {
    const line = document.createElement("div");
    line.classList.toggle("partial", !c.final);
    line.classList.toggle("original", c.role === "source");
    const text = document.createElement("span");
    if (speaker) {
      const label = piece("b", speaker);
      label.style.color = ["#8cece3", "#fed29c", "#bec8ff", "#ffbad5"][stream.id % 4];
      text.append(label, " ");
    }
    text.append(piece("bdi", c.text));
    line.append(text);
    board.append(line);
  }
  empty.hidden = layer || !!entries.length;
  empty.textContent = streams.length ? "已接入，等待下一句" : "选择要显示的内容";
  board.scrollTop = board.scrollHeight;
  if (Number.isFinite(next)) timer = setTimeout(paint, next - now + 1);
}

window.vox.onUpdate(snapshot => {
  data = snapshot;
  paint();
});
