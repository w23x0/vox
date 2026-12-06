package captionstyle

// 常用显示行为预设。每个预设只管显示行为（Zones + Motion），不碰外观；用户选一个起步再微调。
// 来源：观看平台第一轮的 9 个变体（2026-12-06），按用户打分排序（④ 5 分；②⑤ 4 分；①⑥ 3 分；③ 2 分；⑦⑧⑨ 未打分）。
// 哪个场景用哪个预设由第 3 层决定，这里的 Scene 只是给用户看的一句建议。

// Preset 是一个显示行为预设。
type Preset struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Scene   string `json:"scene"`   // 适合什么场景
	Summary string `json:"summary"` // 一句话说明它怎么显示
	Zones   []Zone `json:"zones"`
	Motion  Motion `json:"motion"`
}

// DefaultPreset 是默认样式用的预设（第一轮打分最高）。
const DefaultPreset = "ticker"

var (
	speakLabel = map[string]string{"speak": "我："}
	speakTint  = map[string]string{"speak": "#9fd3ff"}
	listenOnly = []string{"listen"}
	speakOnly  = []string{"speak"}
)

// Presets 返回全部预设（每次一份新副本，调用方可以随意改）。
func Presets() []Preset {
	return []Preset{
		{
			ID: "ticker", Name: "双行跑马灯",
			Scene:   "长时间挂着看直播、视频，视线固定在底部一处",
			Summary: "译文、原文各一条单行横向滚动，新字总在右端逐字淡入，匀速放出；停顿 5 秒淡出；我说的单独一条在顶部。",
			Zones: []Zone{
				{Streams: listenOnly, Show: "target", Unit: "ticker", V: "bottom", H: "center", Offset: 104, Width: 92, Scale: 1},
				{Streams: listenOnly, Show: "source", Unit: "ticker", V: "bottom", H: "center", Offset: 40, Width: 92, Scale: 1},
				{Streams: speakOnly, Show: "target", Unit: "ticker", V: "top", H: "center", Width: 80, Scale: 0.85},
			},
			Motion: Motion{Pace: Pace{Mode: "smooth", CPS: 16, MaxLag: 1200}, Reveal: "fade", RevealMs: 400, Revise: "none", Lift: "slide", LiftMs: 500,
				Exit: Exit{Style: "fade", Hold: 5, Ms: 800}},
		},
		{
			ID: "rollup", Name: "电视滚动字幕",
			Scene:   "连续讲话（直播、讲座、长对白），只想看译文、读起来连贯",
			Summary: "只看译文，连成一段在固定三行里平滑上滚；字匀速打出带光标，未定稿灰显；停顿 6 秒整块淡出；我说的在顶部两行。",
			Zones: []Zone{
				{Streams: listenOnly, Show: "target", Unit: "roll", Lines: 3, V: "bottom", H: "center", Width: 70, Scale: 1},
				{Streams: speakOnly, Show: "target", Unit: "roll", Lines: 2, V: "top", H: "center", Width: 60, Scale: 0.8},
			},
			Motion: Motion{Pace: Pace{Mode: "smooth", CPS: 14, MaxLag: 1500}, Reveal: "type", Revise: "dim", Lift: "slide", LiftMs: 350,
				Exit: Exit{Style: "fade", Hold: 6, Ms: 600}},
		},
		{
			ID: "chat", Name: "聊天气泡",
			Scene:   "语音聊天、双人对话，一眼分清是谁说的",
			Summary: "每句一个气泡，别人说的靠左、我说的靠右，原文小字在气泡里；新词上浮淡入，未定稿灰显；旧气泡平滑上推、越旧越小越淡，最多 4 个。",
			Zones: []Zone{
				{Show: "both", Arrange: "stack", Unit: "cues", Max: 4, V: "bottom", H: "center", Width: 70, Scale: 1, Bubbles: true,
					Sides: map[string]string{"listen": "left", "speak": "right"}},
			},
			Motion: Motion{Pace: Pace{Mode: "raw"}, Reveal: "rise", RevealMs: 300, Revise: "dim", Lift: "slide", LiftMs: 400,
				Exit: Exit{Style: "age", Hold: 12, Ms: 400}},
		},
		{
			ID: "blocks", Name: "双语句块",
			Scene:   "通用：原文译文都要看，画面不想太花",
			Summary: "整句为单位最多叠两句，原文小字在上；字一到就显示，旧句瞬间上移；说完 8 秒淡出；两路混排，我说的标「我：」。",
			Zones: []Zone{
				{Show: "both", Arrange: "stack", Unit: "cues", Max: 2, V: "bottom", H: "center", Width: 80, Scale: 1, Labels: speakLabel},
			},
			Motion: Motion{Pace: Pace{Mode: "raw"}, Reveal: "instant", Revise: "none", Lift: "jump",
				Exit: Exit{Style: "fade", Hold: 8, Ms: 300}},
		},
		{
			ID: "study", Name: "原文顶带 + 译文句段",
			Scene:   "要盯着原文（学语言、核对翻译）",
			Summary: "原文在顶部两行实时滚动（字到就出），译文在底部攒到标点才整段淡入；旧句平滑上移，说完 5 秒上滑淡出；我说的按颜色区分。",
			Zones: []Zone{
				{Show: "source", Unit: "roll", Lines: 2, V: "top", H: "center", Width: 80, Scale: 1.3, Tints: speakTint, Pace: &Pace{Mode: "raw"}, Reveal: "instant"},
				{Show: "target", Unit: "cues", Max: 2, V: "bottom", H: "center", Width: 80, Scale: 1, Tints: speakTint},
			},
			Motion: Motion{Pace: Pace{Mode: "chunk"}, Reveal: "fade", RevealMs: 350, Revise: "none", Lift: "slide", LiftMs: 300,
				Exit: Exit{Style: "slideUp", Hold: 5, Ms: 500}},
		},
		{
			ID: "film", Name: "整句弹出",
			Scene:   "看影视剧：宁可晚一点，也不要看到字在跳",
			Summary: "一次只放一句，整句定稿才淡入弹出，译文大字在上、原文小字在下；下一句直接替换，说完 3 秒消失；我说的标「我：」。",
			Zones: []Zone{
				{Show: "both", Arrange: "under", Unit: "page", V: "bottom", H: "center", Width: 80, Scale: 1, Labels: speakLabel},
			},
			Motion: Motion{Pace: Pace{Mode: "sentence"}, Reveal: "fade", RevealMs: 250, Revise: "none", Lift: "jump",
				Exit: Exit{Style: "fade", Hold: 3, Ms: 250}},
		},
		{
			ID: "columns", Name: "左右对照",
			Scene:   "宽屏上逐句对照阅读，愿意用一点延迟换平稳",
			Summary: "原文左栏、译文右栏逐句对照，固定延迟 1.2 秒后匀速放出，新字模糊到清晰，改写时旧尾巴划掉淡出；旧行渐暗缩小，最多 3 行；我说的缩在右上角。",
			Zones: []Zone{
				{Streams: listenOnly, Show: "both", Arrange: "columns", Unit: "cues", Max: 3, V: "bottom", H: "center", Width: 90, Scale: 1},
				{Streams: speakOnly, Show: "target", Unit: "cues", Max: 2, V: "top", H: "right", Width: 34, Scale: 0.7},
			},
			Motion: Motion{Pace: Pace{Mode: "delay", Delay: 1200, CPS: 10}, Reveal: "blur", RevealMs: 450, Revise: "strike", Lift: "slide", LiftMs: 500,
				Exit: Exit{Style: "age", Hold: 10, Ms: 400}},
		},
		{
			ID: "confirm", Name: "新字发光 · 定稿闪亮",
			Scene:   "在意模型改口：想看清哪些字还没定、什么时候定下来",
			Summary: "整句块最多两句，原文在上；新字先亮强调色再褪成原色，未定稿斜体淡显、定稿那一刻闪一下；旧句平滑上移，说完 6 秒上滑淡出。",
			Zones: []Zone{
				{Show: "both", Arrange: "stack", Unit: "cues", Max: 2, V: "bottom", H: "center", Width: 80, Scale: 1, Labels: speakLabel},
			},
			Motion: Motion{Pace: Pace{Mode: "raw"}, Reveal: "glow", RevealMs: 1200, Revise: "confirm", Lift: "slide", LiftMs: 250,
				Exit: Exit{Style: "slideUp", Hold: 6, Ms: 500}},
		},
		{
			ID: "minimal", Name: "顶部极简",
			Scene:   "打游戏：尽量少遮挡，只要当前这一句的意思",
			Summary: "只放别人说的译文、只留当前一句，放在顶部，攒到标点整段出现，下一句直接替换，说完 2.5 秒就消失。",
			Zones: []Zone{
				{Streams: listenOnly, Show: "target", Unit: "page", V: "top", H: "center", Width: 70, Scale: 1},
			},
			Motion: Motion{Pace: Pace{Mode: "chunk"}, Reveal: "instant", Revise: "none", Lift: "jump",
				Exit: Exit{Style: "cut", Hold: 2.5, Ms: 150}},
		},
	}
}
