import { useEffect, useMemo, useRef, useState } from "react";
import { AlertTriangle, Cable, RefreshCw } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { buildSandboxDocument, HOST_MESSAGE_SOURCE, VIEW_MESSAGE_SOURCE } from "@/framework/plugin-bridge";
import { pluginThemeCSS, useTheme } from "@/framework/theme";
import { hasViewHtml, kindLabels } from "@/lib/workspace";
import type { ViewBundle, ViewData, ViewInfo, ViewSample, ViewSpec, ViewStream } from "@/types";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { PageSourcesInline } from "@/components/PageSources";
import { Spinner } from "@/components/ui/spinner";
import type { PluginState } from "@/types";

function SandboxFrame({
  bundle,
  data,
  refKey,
  onSend,
  onError,
  onShortcut,
}: {
  bundle: ViewBundle;
  data: ViewData | null;
  refKey: string;
  onSend: (value: unknown) => Promise<void>;
  onError: (message: string) => void;
  onShortcut: (key: string) => void;
}) {
  const { resolved } = useTheme();
  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const tokenRef = useRef<string>(crypto.randomUUID());
  const dataRef = useRef<ViewData | null>(data);
  const readyRef = useRef(false);
  const onSendRef = useRef(onSend);
  const onErrorRef = useRef(onError);
  const onShortcutRef = useRef(onShortcut);
  dataRef.current = data;
  onSendRef.current = onSend;
  onErrorRef.current = onError;
  onShortcutRef.current = onShortcut;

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
        key?: string;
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
        case "shortcut":
          if (payload.key) onShortcutRef.current(payload.key);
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

function sampleText(sample: ViewSample): string {
  const value = sample.value;
  if (typeof value === "string") return value;
  if (value && typeof value === "object") return JSON.stringify(value, null, 2);
  return String(value ?? "");
}

function StreamSnapshot({ stream }: { stream: ViewStream }) {
  return (
    <div className="flex flex-col gap-2 rounded-xl border p-4">
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-medium text-sm">{stream.source || stream.session || "内容流"}</span>
        <Badge size="sm" variant="outline">
          {kindLabels[stream.kind] ?? stream.kind}
        </Badge>
        <Badge size="sm" variant="secondary">
          #{stream.id}
        </Badge>
        {stream.received ? (
          <Badge size="sm" variant="info">
            收到的
          </Badge>
        ) : null}
        {stream.language ? <Badge size="sm">{stream.language}</Badge> : null}
        {stream.speaker ? <Badge size="sm">{stream.speaker}</Badge> : null}
      </div>
      {stream.samples.length === 0 ? (
        <p className="text-muted-foreground text-xs">这一路暂时还没有内容。</p>
      ) : (
        <div className="flex flex-col gap-2">
          {stream.samples.map((sample) => (
            <div className="rounded-md bg-muted/50 px-3 py-2 text-sm" key={sample.order}>
              {stream.kind === "captions" && sample.value && typeof sample.value === "object" ? (
                (() => {
                  const caption = sample.value as {
                    role?: string;
                    text?: string;
                    final?: boolean;
                  };
                  return (
                    <span className={caption.final ? "" : "text-muted-foreground"}>
                      {caption.role === "source" ? "原：" : "译："}
                      {caption.text ?? ""}
                    </span>
                  );
                })()
              ) : stream.kind === "text" && typeof sample.value === "string" ? (
                <span className="whitespace-pre-wrap break-words">{sample.value}</span>
              ) : stream.kind === "image" && typeof sample.value === "string" ? (
                <img
                  alt="插件接收到的图片"
                  className="max-h-64 max-w-full rounded-md object-contain"
                  src={`data:image/png;base64,${sample.value}`}
                />
              ) : stream.kind === "voice" && typeof sample.value === "string" ? (
                <span className="text-muted-foreground text-xs">
                  语音帧（PCM16，base64 约 {Math.floor((sample.value.length * 3) / 4)} 字节）
                </span>
              ) : (
                <pre className="whitespace-pre-wrap break-words font-mono text-xs">
                  {sampleText(sample)}
                </pre>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

function DataView({
  plugin,
  info,
  spec,
  data,
  error,
}: {
  plugin: PluginState;
  info: ViewInfo;
  spec: ViewSpec;
  data: ViewData | null;
  error: string;
}) {
  const hasAccepts = (spec.accepts?.length ?? 0) > 0;
  return (
    <div className="min-h-0 flex-1 overflow-auto p-6">
      <div className="mx-auto flex w-full max-w-3xl flex-col gap-4">
        {error ? (
          <Alert variant="error">
            <AlertTriangle />
            <AlertTitle>读取视图数据失败</AlertTitle>
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        {hasAccepts ? (
          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2">
                <Cable className="size-4" />
                页面来源
              </CardTitle>
              <CardDescription>
                这个视图没有自带页面，由 Vox 画出。接入前确认会收到哪种内容；插件不能替用户确认。
              </CardDescription>
            </CardHeader>
            <CardContent>
              <PageSourcesInline info={info} plugin={plugin} spec={spec} />
            </CardContent>
          </Card>
        ) : null}
        <Card>
          <CardHeader>
            <CardTitle>插件提交的状态</CardTitle>
            <CardDescription>来自 viewData 的最近一次 value。</CardDescription>
          </CardHeader>
          <CardContent>
            {data?.value === null || data?.value === undefined ? (
              <p className="text-muted-foreground text-sm">插件还没有提交视图状态。</p>
            ) : (
              <pre className="max-h-80 overflow-auto whitespace-pre-wrap break-words rounded-md bg-muted/50 p-3 font-mono text-xs">
                {JSON.stringify(data.value, null, 2)}
              </pre>
            )}
          </CardContent>
        </Card>
        <div className="flex flex-col gap-3">
          <div>
            <h2 className="font-medium text-sm">内容流快照</h2>
            <p className="text-muted-foreground text-xs">
              授权后在当前快照里查看最近的字幕、文字、声音或图片；完整逐帧请用插件进程端口。
            </p>
          </div>
          {!data || data.streams.length === 0 ? (
            <p className="text-muted-foreground text-sm">还没有授权任何内容流，或最新快照里没有内容。</p>
          ) : (
            data.streams.map((stream) => <StreamSnapshot key={stream.id} stream={stream} />)
          )}
        </div>
      </div>
    </div>
  );
}

export function PluginView({
  plugin,
  info,
  spec,
  onShortcut,
}: {
  plugin: PluginState;
  info: ViewInfo;
  spec: ViewSpec;
  onShortcut: (key: string) => void;
}) {
  const { workspace, viewBundle, viewData, viewEvent } = useAppState();
  const html = hasViewHtml(spec);
  const ref = { id: info.id, instance: info.instance, view: info.view };
  const refKey = `${info.id}:${info.instance}:${info.view}`;
  const [bundle, setBundle] = useState<ViewBundle | null>(null);
  const [bundleError, setBundleError] = useState("");
  const [bundleNonce, setBundleNonce] = useState(0);
  const [data, setData] = useState<ViewData | null>(null);
  const [dataError, setDataError] = useState("");
  const [pageError, setPageError] = useState("");
  const [loading, setLoading] = useState(html);

  useEffect(() => {
    setPageError("");
    setData(null);
    setDataError("");
    if (!html) {
      setBundle(null);
      setLoading(false);
      setBundleError("");
      return;
    }
    let cancelled = false;
    setLoading(true);
    setBundleError("");
    viewBundle(ref)
      .then((next) => {
        if (cancelled) return;
        setBundle(next);
        setBundleError("");
      })
      .catch((err) => {
        if (cancelled) return;
        setBundle(null);
        setBundleError(errorMessage(err));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [html, refKey, bundleNonce, viewBundle]);

  // 工作区每次更新（新的视图数据、字幕或来源授权）都重新取当前视图快照。
  useEffect(() => {
    let cancelled = false;
    viewData(ref)
      .then((next) => {
        if (cancelled) return;
        setData(next);
        setDataError("");
      })
      .catch((err) => {
        if (cancelled) return;
        setDataError(errorMessage(err));
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [refKey, workspace?.revision, viewData]);

  const sendEvent = async (value: unknown) => {
    const size = new TextEncoder().encode(JSON.stringify(value)).length;
    if (size > 64 * 1024) throw new Error("页面事件编码后超过 64 KiB");
    await viewEvent(ref, value);
  };

  if (html) {
    if (loading) {
      return (
        <div className="flex flex-1 items-center justify-center gap-2 text-muted-foreground text-sm">
          <Spinner />
          正在装载插件页面…
        </div>
      );
    }
    if (bundleError || !bundle) {
      return (
        <div className="min-h-0 flex-1 overflow-auto p-6">
          <Alert variant="error">
            <AlertTriangle />
            <AlertTitle>无法装载插件页面</AlertTitle>
            <AlertDescription>
              <p>{bundleError || "页面文件为空"}</p>
              <div>
                <Button size="sm" variant="outline" onClick={() => setBundleNonce((n) => n + 1)}>
                  <RefreshCw />
                  重新装载
                </Button>
              </div>
            </AlertDescription>
          </Alert>
        </div>
      );
    }
    return (
      <div className="flex min-h-0 min-w-[400px] flex-1 flex-col overflow-hidden">
        {pageError ? (
          <div className="shrink-0 p-3 pb-0">
            <Alert variant="error">
              <AlertTriangle />
              <AlertTitle>插件页面出错</AlertTitle>
              <AlertDescription>
                <p className="break-words">{pageError}</p>
              </AlertDescription>
            </Alert>
          </div>
        ) : null}
        <SandboxFrame
          bundle={bundle}
          data={data}
          onError={setPageError}
          onSend={sendEvent}
          onShortcut={onShortcut}
          refKey={`${refKey}:${bundleNonce}`}
        />
      </div>
    );
  }

  return (
    <DataView
      data={data}
      error={dataError || bundleError}
      info={info}
      plugin={plugin}
      spec={spec}
    />
  );
}
