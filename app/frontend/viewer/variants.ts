import type { Pace } from "./recording";

// 显示策略变体。每个变体都是一份数据：渲染器（Screen.tsx）按它把同一份录制画出来。
// 分类维度（每个变体在 dims 里写明取法）：
//   unit 单位与布局 · pair 原文译文摆法 · reveal 新字怎么出现 · burst 突发吐字怎么放出
//   revise 改口过渡 · lift 上浮 · exit 退场 · multi 多路分区

export type Reveal = "instant" | "type" | "fade" | "rise" | "blur" | "glow";
// none 不区分；dim 未定稿灰显、定稿转白；confirm 未定稿斜体淡显、定稿时闪一下；strike 改写时旧尾巴划掉淡出
export type Revise = "none" | "dim" | "confirm" | "strike";
export type ExitStyle = "fade" | "slideUp" | "age" | "cut";

export type Zone = {
  streams?: string[]; // 只放这些路；不写 = 全部
  roles: "both" | "source" | "target";
  arrange?: "stack" | "under" | "columns"; // both 时：原文在上 / 原文在下 / 左右两栏
  unit: "cues" | "page" | "roll" | "ticker";
  max?: number; // cues：最多几句
  lines?: number; // roll：几行
  v: "top" | "bottom"; // 竖直锚定
  offset?: number; // 离锚定边的距离（画布像素），缺省用样式的 marginV
  h?: "left" | "center" | "right";
  width: number; // 占画布宽度百分比
  scale?: number; // 字号倍数
  bubbles?: boolean; // 每句一个气泡（取代整块底板）
  sides?: Record<string, "left" | "right">; // 气泡按路左右分开
  label?: boolean; // 「说出去」加「我：」
  tint?: boolean; // 按路给文字染色
  pace?: Pace; // 覆盖变体的节奏
  reveal?: Reveal;
};

export type Variant = {
  id: string;
  name: string;
  summary: string; // 一句话说明
  dims: Record<"unit" | "pair" | "reveal" | "burst" | "revise" | "lift" | "exit" | "multi", string>;
  pace: Pace;
  reveal: Reveal;
  revealMs: number;
  revise: Revise;
  lift: "jump" | "slide" | "none";
  liftMs: number;
  exit: { style: ExitStyle; hold: number; ms: number }; // hold：说完后停留秒数（0 = 不按时间退场）
  zones: Zone[];
};

export const ROUND = "round-1";

export const variants: Variant[] = [
  {
    id: "v1-baseline",
    name: "① 现状基线",
    summary: "现在悬浮窗的做法：整句为单位最多叠两句，原文小字在上，字一到就整段替换，旧句瞬间上移，说完 8 秒淡出，两路混排、说出去标「我：」。",
    dims: { unit: "整句块，最多 2 句", pair: "原文小字在上", reveal: "直接出现", burst: "原样放出", revise: "不区分", lift: "瞬移", exit: "说完 8 秒淡出 / 超过 2 句挤掉", multi: "混排 + 「我：」" },
    pace: { mode: "raw" }, reveal: "instant", revealMs: 0, revise: "none", lift: "jump", liftMs: 0,
    exit: { style: "fade", hold: 8, ms: 300 },
    zones: [{ roles: "both", arrange: "stack", unit: "cues", max: 2, v: "bottom", width: 80, label: true }],
  },
  {
    id: "v2-rollup",
    name: "② 电视滚动三行",
    summary: "只看译文，文字连成一段在固定三行里滚动（像电视直播字幕），突发的字匀速打出来带光标，未定稿灰显，整行平滑上滚，停顿 6 秒整块淡出；说出去单独在顶部两行。",
    dims: { unit: "连续段落，固定 3 行", pair: "只有译文", reveal: "打字机 + 光标", burst: "匀速放出（落后 1.5 秒就追）", revise: "未定稿灰、定稿转白", lift: "整行平滑滚动", exit: "停顿 6 秒整块淡出", multi: "上下分区（说出去在顶部）" },
    pace: { mode: "smooth", cps: 14, maxLag: 1500 }, reveal: "type", revealMs: 0, revise: "dim", lift: "slide", liftMs: 350,
    exit: { style: "fade", hold: 6, ms: 600 },
    zones: [
      { streams: ["listen"], roles: "target", unit: "roll", lines: 3, v: "bottom", width: 70 },
      { streams: ["speak"], roles: "target", unit: "roll", lines: 2, v: "top", width: 60, scale: 0.8 },
    ],
  },
  {
    id: "v3-popon",
    name: "③ 整句弹出",
    summary: "传统影视字幕：一次只放一句，等整句定稿才淡入弹出（宁可晚不可乱），译文大字在上、原文小字在下，下一句直接替换，说完 3 秒消失，两路混排标「我：」。",
    dims: { unit: "一次一句（翻页）", pair: "译文在上、原文小字在下", reveal: "整句淡入", burst: "整句定稿才放出", revise: "看不到（只显示定稿）", lift: "无（原地替换）", exit: "被下一句替换 / 说完 3 秒", multi: "混排 + 「我：」" },
    pace: { mode: "sentence" }, reveal: "fade", revealMs: 250, revise: "none", lift: "none", liftMs: 0,
    exit: { style: "fade", hold: 3, ms: 250 },
    zones: [{ roles: "both", arrange: "under", unit: "page", v: "bottom", width: 80, label: true }],
  },
  {
    id: "v4-ticker",
    name: "④ 单行跑马灯",
    summary: "译文和原文各一条单行横向滚动（新字总在右端，旧字从左边滑出），新字逐个淡入、匀速放出，停顿 5 秒淡出；说出去单独一条在顶部。",
    dims: { unit: "单行横向滚动", pair: "译文、原文各一条", reveal: "逐字淡入", burst: "匀速放出（落后 1.2 秒就追）", revise: "不区分", lift: "无上浮，横向平移", exit: "从左边滑出 / 停顿 5 秒淡出", multi: "上下分区（说出去在顶部）" },
    pace: { mode: "smooth", cps: 16, maxLag: 1200 }, reveal: "fade", revealMs: 400, revise: "none", lift: "slide", liftMs: 500,
    exit: { style: "fade", hold: 5, ms: 800 },
    zones: [
      { streams: ["listen"], roles: "target", unit: "ticker", v: "bottom", offset: 96, width: 92 },
      { streams: ["listen"], roles: "source", unit: "ticker", v: "bottom", offset: 40, width: 92, scale: 1 },
      { streams: ["speak"], roles: "target", unit: "ticker", v: "top", width: 80, scale: 0.85 },
    ],
  },
  {
    id: "v5-bubbles",
    name: "⑤ 聊天气泡",
    summary: "每句一个气泡，听进来靠左、说出去靠右（像聊天软件），原文小字在气泡里，新词上浮淡入，未定稿灰显，旧气泡平滑上推并逐渐变小变淡，最多 4 个。",
    dims: { unit: "每句一个气泡，最多 4 个", pair: "原文小字在气泡内上方", reveal: "逐段上浮淡入", burst: "原样放出", revise: "未定稿灰、定稿转白", lift: "平滑上推", exit: "越旧越小越淡，12 秒后淡出", multi: "左右分开（像聊天）" },
    pace: { mode: "raw" }, reveal: "rise", revealMs: 300, revise: "dim", lift: "slide", liftMs: 400,
    exit: { style: "age", hold: 12, ms: 400 },
    zones: [{ roles: "both", arrange: "stack", unit: "cues", max: 4, v: "bottom", width: 70, bubbles: true, sides: { listen: "left", speak: "right" } }],
  },
  {
    id: "v6-split",
    name: "⑥ 原文顶带 + 译文按句段",
    summary: "原文和译文拆开：原文在顶部两行实时滚动（字到就出），译文在底部攒到标点才整段淡入，旧句平滑上移、说完 5 秒向上滑走；两路不加标签、按颜色区分。",
    dims: { unit: "上下两带：原文滚动带 + 译文句块", pair: "原文在顶、译文在底，彼此分离", reveal: "原文直接出现；译文整段淡入", burst: "原文原样；译文攒到标点整段放出", revise: "不区分", lift: "平滑上移", exit: "说完 5 秒上滑淡出", multi: "混排，按颜色区分" },
    pace: { mode: "chunk" }, reveal: "fade", revealMs: 350, revise: "none", lift: "slide", liftMs: 300,
    exit: { style: "slideUp", hold: 5, ms: 500 },
    zones: [
      { roles: "source", unit: "roll", lines: 2, v: "top", width: 80, scale: 1.3, tint: true, pace: { mode: "raw" }, reveal: "instant" },
      { roles: "target", unit: "cues", max: 2, v: "bottom", width: 80, tint: true },
    ],
  },
  {
    id: "v7-columns",
    name: "⑦ 左右对照 · 延迟匀速",
    summary: "原文左栏、译文右栏逐句对照，整体固定延迟 1.2 秒后匀速放出（换取平稳），新字模糊到清晰，改写时旧尾巴划掉淡出，旧行渐暗缩小，最多 3 行；说出去缩在右上角。",
    dims: { unit: "对照行，最多 3 行", pair: "左右两栏（原文左、译文右）", reveal: "模糊→清晰", burst: "固定延迟 1.2 秒后匀速", revise: "改写时旧尾巴划掉淡出", lift: "平滑上移", exit: "越旧越暗越小，10 秒后淡出", multi: "说出去缩在右上角" },
    pace: { mode: "delay", delay: 1200, cps: 10 }, reveal: "blur", revealMs: 450, revise: "strike", lift: "slide", liftMs: 500,
    exit: { style: "age", hold: 10, ms: 400 },
    zones: [
      { streams: ["listen"], roles: "both", arrange: "columns", unit: "cues", max: 3, v: "bottom", width: 90 },
      { streams: ["speak"], roles: "target", unit: "cues", max: 2, v: "top", h: "right", width: 34, scale: 0.7 },
    ],
  },
  {
    id: "v8-confirm",
    name: "⑧ 新字发光 · 定稿闪亮",
    summary: "整句块最多两句，原文在上，新字先亮黄再褪成白色，未定稿斜体半透明、定稿那一刻整句闪一下，旧句平滑上移，说完 6 秒向上滑走，两路混排标「我：」。",
    dims: { unit: "整句块，最多 2 句", pair: "原文小字在上", reveal: "新字亮黄后褪白", burst: "原样放出", revise: "未定稿斜体淡显，定稿闪一下", lift: "平滑上移", exit: "说完 6 秒上滑淡出", multi: "混排 + 「我：」" },
    pace: { mode: "raw" }, reveal: "glow", revealMs: 1200, revise: "confirm", lift: "slide", liftMs: 250,
    exit: { style: "slideUp", hold: 6, ms: 500 },
    zones: [{ roles: "both", arrange: "stack", unit: "cues", max: 2, v: "bottom", width: 80, label: true }],
  },
  {
    id: "v9-minimal",
    name: "⑨ 顶部极简单句",
    summary: "只放听进来的译文、只留当前一句，放在屏幕顶部，攒到标点整段出现，下一句直接替换，说完 2.5 秒就消失；不显示说出去。",
    dims: { unit: "只留当前一句", pair: "只有译文", reveal: "直接出现", burst: "攒到标点整段放出", revise: "不区分", lift: "无（原地替换）", exit: "被替换 / 说完 2.5 秒", multi: "只显示听进来" },
    pace: { mode: "chunk" }, reveal: "instant", revealMs: 0, revise: "none", lift: "none", liftMs: 0,
    exit: { style: "cut", hold: 2.5, ms: 150 },
    zones: [{ streams: ["listen"], roles: "target", unit: "page", v: "top", width: 70 }],
  },
];
