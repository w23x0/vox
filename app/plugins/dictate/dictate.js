(() => {
  const send = (value) => window.vox.send(value);
  const el = (id) => document.getElementById(id);
  const queryInput = el("query"), problem = el("problem"), history = el("history");
  const preview = el("preview"), hint = el("hint"), hotkeyBox = el("hotkey");
  const startBtn = el("start"), stopBtn = el("stop"), cancelBtn = el("cancel"), retryBtn = el("retry");
  let query = "";
  let queryTimer = 0;
  let shownHistory = "";

  const dayName = new Intl.DateTimeFormat("zh-CN", { month: "long", day: "numeric", weekday: "short" });
  const clock = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false });
  function dayLabel(time) {
    const start = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
    const ago = Math.round((start(new Date()) - start(time)) / 864e5);
    return ago === 0 ? "今天" : ago === 1 ? "昨天" : dayName.format(time);
  }
  function button(text, title, onClick) {
    const b = document.createElement("button");
    b.className = "icon"; b.type = "button"; b.textContent = text; b.title = title;
    b.addEventListener("click", onClick);
    return b;
  }
  function renderHistory(v) {
    // 录音预览和热键状态也会触发更新，历史没变就不重建，免得打断正在看或正在点的内容。
    const key = JSON.stringify([v.history, query, v.model, new Date().toDateString()]);
    if (key === shownHistory) return;
    shownHistory = key;
    const atBottom = history.scrollHeight - history.scrollTop - history.clientHeight < 24;
    history.replaceChildren();
    const entries = v.history?.entries ?? [];
    if (!entries.length) {
      const box = document.createElement("div"); box.className = "empty";
      const h = document.createElement("h2"); h.textContent = query ? "没有找到" : "还没有说过话";
      const p = document.createElement("p");
      p.textContent = query ? `说过的话里没有“${query}”` : (v.model ? "说过的话会按时间留在这里，只存在本机。" : "先到「插件」页展开 dictate 的设置，填上识别模型。");
      box.append(h, p); history.append(box); return;
    }
    if (v.history.total > entries.length) {
      const more = document.createElement("p"); more.className = "more";
      more.textContent = `更早还有 ${v.history.total - entries.length} 条，用搜索找`; history.append(more);
    }
    const groups = [];
    for (const e of [...entries].reverse()) {
      const name = dayLabel(new Date(e.time));
      if (groups.length && groups[groups.length - 1].name === name) groups[groups.length - 1].items.push(e);
      else groups.push({ name, items: [e] });
    }
    for (const g of groups) {
      const h = document.createElement("div"); h.className = "day"; h.textContent = g.name; history.append(h);
      for (const e of g.items) {
        const row = document.createElement("article"); row.className = "entry";
        const time = document.createElement("time"); time.textContent = clock.format(new Date(e.time));
        const text = document.createElement("p");
        if (e.error) { text.className = "error"; text.textContent = e.error; }
        else text.textContent = e.text;
        const actions = document.createElement("div"); actions.className = "actions";
        if (e.text) actions.append(button("复制", "复制", () => send({ copy: e.id })));
        actions.append(button("删除", "删除", () => send({ delete: e.id })));
        row.append(time, text, actions);
        history.append(row);
      }
    }
    if (atBottom) history.scrollTop = history.scrollHeight;
  }
  function renderHotkey(v) {
    hotkeyBox.replaceChildren();
    const label = document.createElement("span");
    if (v.hotkey?.active) {
      const trig = document.createElement("span"); trig.className = "trigger"; trig.textContent = v.hotkey.trigger || "未分配按键";
      const mode = document.createElement("span"); mode.className = "mode";
      mode.textContent = v.hotkeyMode === "toggle" ? "按一下开始" : "按住说话";
      hotkeyBox.append(trig, mode);
    } else {
      label.textContent = v.hotkey?.supported ? "热键未启用" : "当前桌面不支持全局热键";
      hotkeyBox.append(label);
    }
    if (v.hotkey?.supported) {
      const toggle = button(v.hotkey.active ? "停用热键" : "启用热键", "", () => send({ hotkeyEnabled: !v.hotkey.active }));
      toggle.className = "btn"; toggle.style.height = "26px"; toggle.disabled = Boolean(v.hotkey.binding);
      hotkeyBox.append(toggle);
      if (v.hotkey.active && v.hotkey.canConfigure) {
        const change = button("改键", "", () => send({ configureHotkey: true }));
        change.className = "btn"; change.style.height = "26px";
        hotkeyBox.append(change);
      }
    }
  }
  function render(v) {
    const d = v.dictation ?? { state: "idle", level: 0 };
    preview.textContent = d.preview || "";
    preview.hidden = !d.preview && d.state !== "recording";
    const recording = d.state === "recording";
    startBtn.hidden = recording;
    stopBtn.hidden = !recording;
    cancelBtn.hidden = !recording;
    retryBtn.hidden = recording || !d.retryable;
    startBtn.disabled = !v.model;
    retryBtn.disabled = recording;
    if (recording) {
      hint.textContent = d.live ? "正在听，边说边出字" : "正在录音";
      const lv = document.createElement("span"); lv.className = "level";
      const bar = document.createElement("span"); bar.style.width = `${Math.min(100, Math.max(0, d.level * 100))}%`;
      lv.append(bar); hint.append(lv);
    } else if (d.state === "transcribing") {
      hint.textContent = "正在识别";
    } else if (!v.model) {
      hint.textContent = "先到「插件」页给 dictate 填识别模型";
    } else if (v.hotkey?.active) {
      hint.textContent = v.hotkeyMode === "toggle" ? "按一下热键开始说话，文字会进当前窗口" : "按住热键说话，文字会进当前窗口";
    } else {
      hint.textContent = "在这里说的话会复制到剪贴板";
    }
    const msg = v.problem || v.history?.error || (d.last && (!d.last.ok || d.last.warning) ? d.last.message : "");
    problem.textContent = msg || "";
    problem.hidden = !msg;
    renderHotkey(v);
    renderHistory(v);
    const hasQuery = (v.history?.all ?? 0) > 0 || Boolean(query);
    queryInput.hidden = !hasQuery;
    if (document.activeElement !== queryInput && queryInput.value !== query) queryInput.value = query;
  }
  queryInput.addEventListener("input", () => {
    query = queryInput.value;
    clearTimeout(queryTimer);
    queryTimer = setTimeout(() => send({ query }), 80);
  });
  queryInput.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { queryInput.value = ""; query = ""; send({ query: "" }); }
  });
  startBtn.addEventListener("click", () => send({ record: "start" }));
  stopBtn.addEventListener("click", () => send({ record: "stop" }));
  cancelBtn.addEventListener("click", () => send({ record: "cancel" }));
  retryBtn.addEventListener("click", () => send({ retry: true }));
  // onUpdate 给的是整份视图快照，进程提交的内容在 value 里，进程还没提交时是 null。
  window.vox.onUpdate(({ value }) => { if (value) render(value); });
})();
