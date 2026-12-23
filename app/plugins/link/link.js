const phases = { connecting: "连接中", connected: "已连接", error: "连不上" };
const sorts = { captions: "字幕", dub: "译音", voice: "原声", text: "文字", image: "图片" };
const names = new Intl.DisplayNames(["zh"], { type: "language" });
const [title, message, device, people, receive] = ["strong", "#message", "#device", "section", "footer"].map((s) => document.querySelector(s));
const el = (tag, text, more) => Object.assign(document.createElement(tag), { textContent: text }, more);
const items = (arrow, list) => list.map((i) => el("span", `${arrow} ${i.language ? names.of(i.language) : ""}${sorts[i.sort]}`, { className: i.on ? "on" : "" }));

window.vox.onUpdate(({ value }) => {
  if (!value) return;
  title.textContent = phases[value.phase];
  title.dataset.phase = value.phase;
  message.textContent = value.message ?? "";
  device.textContent = value.message && value.phase !== "connected" ? value.device ?? "" : "";
  people.replaceChildren(...(value.people ?? []).map((p) => {
    const row = el("div", "");
    row.append(el("span", p.name), ...items("↓", p.get), ...items("↑", p.give));
    return row;
  }));
  const chosen = value.receive ?? [];
  receive.replaceChildren(...(value.phase === "connected" ? Object.entries(sorts) : []).map(([id, label]) => {
    const on = chosen.includes(id);
    const button = el("button", label, { onclick: () => window.vox.send({ receive: on ? chosen.filter((s) => s !== id) : [...chosen, id] }) });
    button.ariaPressed = String(on);
    return button;
  }));
});
