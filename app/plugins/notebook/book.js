const input = document.querySelector("input");
const send = document.querySelector(".compose button");
const log = document.getElementById("log");
const begin = document.getElementById("new");

function text(tag, content) {
  const node = document.createElement(tag);
  node.textContent = content;
  return node;
}

window.vox.onUpdate(({ value }) => {
  if (!value) return;
  document.getElementById("session").textContent = "会话 " + value.session;
  const follow = log.scrollHeight - log.scrollTop - log.clientHeight < 24;
  log.replaceChildren();
  if (!value.items.length) {
    const empty = text("p", "发布的内容留在本机。选择去向后，新的发言才会送过去。");
    log.append(empty);
  }
  for (const item of value.items) {
    const row = document.createElement("article");
    row.append(text("b", item.speaker || "字幕"), text("span", item.text));
    row.classList.toggle("draft", !item.final);
    log.append(row);
  }
  if (follow) log.scrollTop = log.scrollHeight;
});
input.oninput = () => { send.disabled = !input.value.trim(); };
input.onkeydown = event => {
  if (event.key === "Enter" && !event.isComposing) {
    event.preventDefault();
    send.click();
  }
};
send.onclick = () => {
  if (!input.value.trim()) return;
  window.vox.send({ write: input.value });
  input.value = "";
  send.disabled = true;
  input.focus();
};
begin.onclick = () => {
  window.vox.send({ new: true });
  input.focus();
};
