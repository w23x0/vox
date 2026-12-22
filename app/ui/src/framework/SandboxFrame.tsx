import { useEffect, useMemo, useRef } from "react";
import { errorMessage } from "@/framework/app-state";
import { buildSandboxDocument, HOST_MESSAGE_SOURCE, VIEW_MESSAGE_SOURCE } from "@/framework/plugin-bridge";
import { pluginThemeCSS, useTheme } from "@/framework/theme";
import type { ViewBundle, ViewData } from "@/types";

// 把插件自带的一页装进沙盒，并在页面和 Vox 之间传数据、操作和主题。只管装载，不管摆在哪里。
export function SandboxFrame({
  bundle,
  data,
  refKey,
  onSend,
  onError,
}: {
  bundle: ViewBundle;
  data: ViewData | null;
  refKey: string;
  onSend: (value: unknown) => Promise<void>;
  onError: (message: string) => void;
}) {
  const { resolved } = useTheme();
  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const tokenRef = useRef<string>(crypto.randomUUID());
  const dataRef = useRef<ViewData | null>(data);
  const readyRef = useRef(false);
  const onSendRef = useRef(onSend);
  const onErrorRef = useRef(onError);
  dataRef.current = data;
  onSendRef.current = onSend;
  onErrorRef.current = onError;

  // 同一个视图实例只生成一次文档；主题变化通过消息更新，不重载页面丢状态。
  const documentHtml = useMemo(() => {
    tokenRef.current = crypto.randomUUID();
    return buildSandboxDocument({
      html: bundle.html,
      css: bundle.css,
      script: bundle.script,
      interactive: bundle.interactive,
      token: tokenRef.current,
      themeCSS: pluginThemeCSS(),
      dark: resolved === "dark",
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [bundle, refKey]);

  useEffect(() => {
    readyRef.current = false;
  }, [documentHtml]);

  useEffect(() => {
    const post = (message: Record<string, unknown>) => {
      iframeRef.current?.contentWindow?.postMessage(
        { source: HOST_MESSAGE_SOURCE, token: tokenRef.current, ...message },
        "*",
      );
    };
    const onMessage = (event: MessageEvent) => {
      if (event.source !== iframeRef.current?.contentWindow) return;
      const payload = event.data as {
        source?: string;
        token?: string;
        type?: string;
        value?: unknown;
        message?: string;
      };
      if (!payload || payload.source !== VIEW_MESSAGE_SOURCE || payload.token !== tokenRef.current) return;
      switch (payload.type) {
        case "ready":
          readyRef.current = true;
          post({ type: "data", value: dataRef.current });
          post({
            type: "theme",
            css: pluginThemeCSS(),
            dark: document.documentElement.classList.contains("dark"),
          });
          break;
        case "send":
          void onSendRef.current(payload.value).catch((err) => onErrorRef.current(errorMessage(err)));
          break;
        case "error":
          onErrorRef.current(payload.message || "页面脚本出错");
          break;
        default:
          break;
      }
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, []);

  useEffect(() => {
    if (!readyRef.current) return;
    iframeRef.current?.contentWindow?.postMessage(
      { source: HOST_MESSAGE_SOURCE, token: tokenRef.current, type: "data", value: data },
      "*",
    );
  }, [data]);

  useEffect(() => {
    if (!readyRef.current) return;
    iframeRef.current?.contentWindow?.postMessage(
      {
        source: HOST_MESSAGE_SOURCE,
        token: tokenRef.current,
        type: "theme",
        css: pluginThemeCSS(),
        dark: resolved === "dark",
      },
      "*",
    );
  }, [resolved]);

  return (
    <iframe
      ref={iframeRef}
      className="h-full w-full flex-1 border-0 bg-background"
      referrerPolicy="no-referrer"
      sandbox="allow-scripts"
      srcDoc={documentHtml}
      title="插件页面"
    />
  );
}
