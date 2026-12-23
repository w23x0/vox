// 与 app/desktop、app/plugin 输出到 JSON 的结构对应。窗口只读这些结构并通过 Core.Call 调方法。

export type Port = {
  id: string;
  name: string;
  kind: "text" | "captions" | "voice" | "image" | string;
  language?: string;
  rate?: number;
  received?: boolean;
  scope?: "local" | "private" | "public" | string;
  /** 由 Vox 直接送到系统的去向，现在只有屏幕字幕。 */
  to?: "screen" | string;
};

export type Setting = {
  id: string;
  label: string;
  kind?: "" | "language" | "model" | string;
  hint?: string;
  default?: string;
  models?: string[];
  required?: boolean;
};

export type ViewSpec = {
  id: string;
  name: string;
  html?: string;
  css?: string;
  script?: string;
};

export type Manifest = {
  version: number;
  id: string;
  name: string;
  description?: string;
  entry?: string;
  inputs?: Port[];
  outputs?: Port[];
  settings?: Setting[];
  views?: ViewSpec[];
};

export type PluginSource = {
  repo?: string;
  tag?: string;
  commit?: string;
  asset?: string;
  sha256?: string;
  installedAt?: string;
};

export type ViewRef = {
  id: string;
  instance: number;
  view: string;
};

export type ViewInfo = ViewRef & {
  revision: number;
};

export type StreamInfo = {
  provider?: string;
  id: number;
  name: string;
  kind: string;
  language?: string;
  received?: boolean;
  session?: string;
  source?: string;
  track?: string;
  utterance?: string;
  speaker?: string;
  rate?: number;
  microphone?: boolean;
};

export type RequestInfo = {
  usePersonalLanguage?: boolean;
  port: Port;
  language?: string;
  target: string;
  revision: number;
  stream: number;
  input?: number;
  rate?: number;
  source?: string;
  model?: string;
  translate?: string;
  problem?: string;
};

export type PluginState = {
  manifest: Manifest;
  enabled: boolean;
  running: boolean;
  ready: boolean;
  problem?: string;
  status?: string;
  settings: Record<string, string>;
  source?: PluginSource;
  views: ViewInfo[];
  requests: RequestInfo[];
};

export type Workspace = {
  personalLanguage?: string;
  revision: number;
  paused: boolean;
  problem?: string;
  plugins: PluginState[];
  streams: StreamInfo[];
};

export type ViewBundle = {
  html: string;
  css?: string;
  script?: string;
  interactive: boolean;
};

export type ViewSample = {
  order: number;
  value: unknown;
};

export type ViewStream = {
  id: number;
  kind: string;
  language?: string;
  rate?: number;
  received?: boolean;
  session?: string;
  source?: string;
  track?: string;
  speaker?: string;
  samples: ViewSample[];
};

export type ViewData = {
  revision: number;
  value: unknown;
  settings: Record<string, string>;
};

export type PluginReleaseAsset = {
  name: string;
  size: number;
};

export type PluginRelease = {
  tag: string;
  name?: string;
  prerelease?: boolean;
  publishedAt?: string;
  body?: string;
  assets: PluginReleaseAsset[];
};

export type ChannelInfo = {
  id: string;
  name: string;
  driver: string;
  endpoint?: string;
  key: boolean;
  models: { id: string; title?: string; api?: string; unavailable?: string }[];
};

export type AvailableModel = {
  model: string;
  title?: string;
  unavailable?: string;
};

export type HotkeyState = {
  supported: boolean;
  active: boolean;
  binding: boolean;
  trigger?: string;
  error?: string;
};

export type ScreenState = {
  /** 点得到：能拖动、往回翻。否则鼠标直接穿过去。 */
  grab: boolean;
  problem?: string;
  hotkey: HotkeyState;
};

export type State = {
  screen: ScreenState;
  shell: string;
  pid: number;
  started: string;
  autostart: { enabled: boolean; shell?: string; exec?: string; error?: string };
  channels: {
    dir: string;
    fresh: boolean;
    error?: string;
    list: ChannelInfo[];
  };
  protocols: ProtocolInfo[];
  models: AvailableModel[];
  output: {
    session: string;
    clipboard: string[];
    paste: string[];
    hint?: string;
  };
  languages: LanguageInfo[];
};

export type LanguageInfo = { code: string; name: string };

export type ProtocolInfo = {
  driver: string;
  name: string;
  endpoint: string;
  apis?: { id: string; title: string }[];
  models?: { id: string; title: string }[];
};

export type ProgramInfo = {
  id: string;
  name: string;
  detail: string;
};

export type VoxdEvent = {
  event: string;
  data?: unknown;
};

export type ConnectionState = "connecting" | "connected" | "disconnected";

export type VoxHost = {
  platform: string;
  call(method: string, params?: unknown): Promise<unknown>;
  startBackend(): Promise<void>;
  startEvents(): void;
  onEvent(listener: (event: VoxdEvent) => void): () => void;
  pickDirectory(): Promise<string | null>;
  setWindowTheme(colors: { background: string; foreground: string }): void;
};

declare global {
  interface Window {
    voxHost: VoxHost;
  }
}
