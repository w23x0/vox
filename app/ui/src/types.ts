// 与 app/desktop、app/plugin 输出到 JSON 的结构对应。窗口只读这些结构并通过 Core.Call 调方法。

export type Port = {
  id: string;
  name: string;
  kind: "text" | "captions" | "voice" | "image" | string;
  language?: string;
  rate?: number;
  received?: boolean;
  scope?: "local" | "private" | "public" | string;
};

export type Setting = {
  id: string;
  label: string;
  kind?: "" | "language" | string;
  hint?: string;
  default?: string;
};

export type ViewSpec = {
  id: string;
  name: string;
  html?: string;
  css?: string;
  script?: string;
  accepts?: string[];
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
  capabilities?: string[];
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
  streams: number[];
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

export type OutputStep = {
  processor?: string;
  profile?: string;
  input: { kind: string; language?: string; rate?: number };
  output: { kind: string; language?: string; rate?: number };
  elapsed?: unknown;
  payment?: unknown;
};

export type OutputPath = {
  steps: OutputStep[];
  timing?: unknown;
  excluded?: string;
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
  pending?: boolean;
  reason?: string;
  path?: OutputPath;
  source?: string;
  profile?: string;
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
  grantedCapabilities: string[];
  source?: PluginSource;
  views: ViewInfo[];
  requests: RequestInfo[];
};

export type ProcessorInfo = {
  id: string;
  input: { kind: string; language?: string; rate?: number };
  output: { kind: string; language?: string; rate?: number };
};

export type Workspace = {
  personalLanguage?: string;
  revision: number;
  paused: boolean;
  problem?: string;
  plugins: PluginState[];
  streams: StreamInfo[];
  processors?: ProcessorInfo[];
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
  streams: ViewStream[];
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

export type TranscribeModel = {
  profile: string;
  label: string;
  languages?: string[];
  autoLanguage: boolean;
  anyLanguage?: boolean;
  rate: number;
  realtime?: boolean;
  unavailable?: string;
};

export type TranslationModel = {
  profile: string;
  label: string;
  rate: number;
  playback: boolean;
  ability?: unknown;
  unavailable?: string;
};

export type State = {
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
  protocols: unknown[];
  models: TranscribeModel[];
  translations: TranslationModel[];
  output: {
    session: string;
    clipboard: string[];
    paste: string[];
    hint?: string;
  };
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
