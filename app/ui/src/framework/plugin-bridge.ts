// 插件页面沙盒的桥接脚本与消息约定。
// 页面放进 srcdoc iframe，sandbox="allow-scripts" 且不带 allow-same-origin：
// 与 Vox 窗口、其他插件页面都不同源，没有网络、本机文件、浏览器存储、剪贴板和麦克风。

export const VIEW_MESSAGE_SOURCE = "vox-view";
export const HOST_MESSAGE_SOURCE = "vox-host";

export type ViewToHostMessage =
  | { source: typeof VIEW_MESSAGE_SOURCE; token: string; type: "ready" }
  | { source: typeof VIEW_MESSAGE_SOURCE; token: string; type: "send"; value: unknown }
  | { source: typeof VIEW_MESSAGE_SOURCE; token: string; type: "error"; message: string }
  | { source: typeof VIEW_MESSAGE_SOURCE; token: string; type: "shortcut"; key: string };

export type HostToViewMessage =
  | { source: typeof HOST_MESSAGE_SOURCE; token: string; type: "data"; value: unknown }
  | { source: typeof HOST_MESSAGE_SOURCE; token: string; type: "theme"; css: string; dark: boolean };

export const PLUGIN_BASE_CSS = `
html, body { height: 100%; margin: 0; }
body {
  background: var(--vox-background);
  color: var(--vox-foreground);
  font: 14px/1.5 var(--vox-font-sans, system-ui, sans-serif);
  -webkit-font-smoothing: antialiased;
}
*, *::before, *::after { box-sizing: border-box; }
`;

export const PLUGIN_CSP =
  "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; frame-src 'none'; object-src 'none'";

function escapeScriptText(text: string): string {
  // 防止插件脚本或样式文本提前闭合宿主生成的标签。
  return text.replace(/<\/script/gi, "<\\/script");
}

function escapeStyleText(text: string): string {
  return text.replace(/<\/style/gi, "<\\/style");
}

function bridgeScript(token: string, interactive: boolean): string {
  const tokenLiteral = JSON.stringify(token);
  const interactiveLiteral = JSON.stringify(interactive);
  return `(function () {
  var TOKEN = ${tokenLiteral};
  var INTERACTIVE = ${interactiveLiteral};
  var current = null;
  var listeners = [];
  function report(err) {
    var message = err && err.message ? String(err.message) : String(err);
    try { parent.postMessage({ source: "vox-view", token: TOKEN, type: "error", message: message }, "*"); } catch (_) {}
  }
  function deliver(value) {
    current = value;
    for (var i = 0; i < listeners.length; i++) {
      try { listeners[i](value); } catch (err) { report(err); }
    }
  }
  function applyTheme(css, dark) {
    var style = document.getElementById("vox-theme");
    if (!style) {
      style = document.createElement("style");
      style.id = "vox-theme";
      document.head.appendChild(style);
    }
    style.textContent = css || "";
    document.documentElement.classList.toggle("dark", Boolean(dark));
  }
  window.vox = {
    mode: "inline",
    interactive: INTERACTIVE,
    onUpdate: function (listener) {
      if (typeof listener !== "function") throw new TypeError("onUpdate 需要一个函数");
      listeners.push(listener);
      if (current !== null) {
        var snapshot = current;
        queueMicrotask(function () {
          if (listeners.indexOf(listener) >= 0) {
            try { listener(snapshot); } catch (err) { report(err); }
          }
        });
      }
      return function () {
        var index = listeners.indexOf(listener);
        if (index >= 0) listeners.splice(index, 1);
      };
    },
    send: function (value) {
      if (!INTERACTIVE) throw new Error("这个页面没有对应进程，不能发送操作");
      parent.postMessage({ source: "vox-view", token: TOKEN, type: "send", value: value }, "*");
    }
  };
  window.addEventListener("message", function (event) {
    if (event.source !== parent) return;
    var data = event.data;
    if (!data || data.source !== "vox-host" || data.token !== TOKEN) return;
    if (data.type === "data") deliver(data.value);
    else if (data.type === "theme") applyTheme(data.css, data.dark);
  });
  // 和普通页面一样拦住默认表单提交，插件自己处理回车。
  document.addEventListener("submit", function (event) { event.preventDefault(); }, true);
  window.addEventListener("error", function (event) {
    report(event.error || event.message || "页面脚本出错");
  });
  window.addEventListener("unhandledrejection", function (event) {
    report(event.reason || "页面脚本出错");
  });
  // 焦点在页面里时把 Ctrl/Cmd K、Ctrl/Cmd , 转给 Vox 窗口。
  window.addEventListener("keydown", function (event) {
    if (!(event.ctrlKey || event.metaKey) || event.altKey) return;
    var key = event.key.toLowerCase();
    if (key !== "k" && key !== ",") return;
    setTimeout(function () {
      if (event.defaultPrevented) return;
      try { parent.postMessage({ source: "vox-view", token: TOKEN, type: "shortcut", key: key }, "*"); } catch (_) {}
    }, 0);
  });
  parent.postMessage({ source: "vox-view", token: TOKEN, type: "ready" }, "*");
})();`;
}

export type SandboxDocumentInput = {
  html: string;
  css?: string;
  script?: string;
  interactive: boolean;
  token: string;
  themeCSS: string;
  dark: boolean;
};

export function buildSandboxDocument(input: SandboxDocumentInput): string {
  const darkClass = input.dark ? ' class="dark"' : "";
  return `<!doctype html>
<html${darkClass} lang="zh-CN">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${PLUGIN_CSP}">
<meta name="viewport" content="width=device-width, initial-scale=1">
<style id="vox-theme">${escapeStyleText(input.themeCSS)}</style>
<style id="vox-base">${escapeStyleText(PLUGIN_BASE_CSS)}</style>
<style id="vox-plugin-css">${escapeStyleText(input.css ?? "")}</style>
<script>${escapeScriptText(bridgeScript(input.token, input.interactive))}</script>
</head>
<body>
${input.html}
<script>${escapeScriptText(input.script ?? "")}</script>
</body>
</html>`;
}
