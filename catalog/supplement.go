package catalog

// 阿里云实时模型补充表（人工维护，合并时优先级最高）。末尾另有几条上游还没收录的新模型（Google 转写）。
//
// 收这些是因为 models.dev 和 LiteLLM 基本不收阿里云的实时类模型（实时翻译、实时 ASR/TTS、Omni-Realtime），
// 而它们恰好是 Vox 的主力。
//
// 来源与核对（2026-12-06，逐项在官方计价页上读到）：
//
//	中国内地（北京，人民币）  https://help.aliyun.com/zh/model-studio/model-pricing           → provider "alibaba-cn"
//	国际（新加坡，美元）      https://www.alibabacloud.com/help/en/model-studio/model-pricing → provider "alibaba"
//	上下文/最大输入输出       https://help.aliyun.com/zh/model-studio/qwen3-livetranslate-flash-realtime
//	                          https://help.aliyun.com/zh/model-studio/realtime
//	已下线模型                https://help.aliyun.com/zh/model-studio/model-depreciation（2026-10-10 下线批次）
//
// 口径说明：
//   - 两张计价页都会把另一地域的价格按汇率折算后列出；这里只取各自的原币种那一栏（中文页取北京人民币、英文页取新加坡美元）。
//   - 某模型在英文页的新加坡栏里没有条目，就只收 alibaba-cn（英文页没明说「不售」，只是没列）。
//   - 免费额度两张页面的说法互相矛盾（中文页写「仅北京有」、英文页写「仅新加坡有」），Note 里按各自页面原话记录。
//   - TTS 价格页写「每万字符」，这里换成每 100 万字符（×100）；阿里云计字符时一个汉字算 2 个字符。
//   - 上下文长度：ASR/TTS 类模型官方模型页写「—」，没有数值，留 0。
//   - 查不到价格的（已下线模型）Price.Unverified = true，Rates 留空或只放二手数字并在 Note 写明出处。

const (
	aliRefCN    = "https://help.aliyun.com/zh/model-studio/model-pricing"
	aliRefIntl  = "https://www.alibabacloud.com/help/en/model-studio/model-pricing"
	aliRefDepr  = "https://help.aliyun.com/zh/model-studio/model-depreciation"
	aliChecked  = "2026-12-06"
	aliSunset   = "计划 2027-03-01 下线（官方下线页，以实际变更为准）。"
	aliFreeCN   = "北京免费额度 "
	aliFreeIntl = "新加坡免费额度 "
)

func aliCN(rates map[Meter]float64, note string) *Price {
	return &Price{Currency: "CNY", Rates: rates, Source: "vox", Ref: aliRefCN, Checked: aliChecked, Note: note}
}

func aliIntl(rates map[Meter]float64, note string) *Price {
	return &Price{Currency: "USD", Rates: rates, Source: "vox", Ref: aliRefIntl, Checked: aliChecked, Note: note}
}

// aliBoth 生成同一模型的北京、新加坡两条；intl 为 nil 表示新加坡栏没有这个模型。
func aliBoth(m Model, cn, intl *Price) []Model {
	a := m
	a.Provider, a.Price = "alibaba-cn", cn
	out := []Model{a}
	if intl != nil {
		b := m
		b.Provider, b.Price = "alibaba", intl
		out = append(out, b)
	}
	return out
}

// aliGone 是已下线、官方计价页已无条目的模型。
func aliGone(m Model, note string, rates map[Meter]float64) []Model {
	m.Provider, m.Status = "alibaba-cn", "deprecated"
	if rates == nil {
		rates = map[Meter]float64{}
	}
	m.Price = &Price{Currency: "CNY", Rates: rates, Source: "vox", Ref: aliRefDepr, Checked: aliChecked, Unverified: true, Note: note}
	return []Model{m}
}

var supplement = buildSupplement()

func buildSupplement() []Model {
	var s []Model
	add := func(ms ...[]Model) {
		for _, m := range ms {
			s = append(s, m...)
		}
	}

	// ---- 实时翻译（LiveTranslate）----
	// 计价列：输入音频 / 输入图片 / 输出文本 / 输出音频，每百万 token。
	// 音频按 token 折算：输入每秒 7 token，输出每秒 12.5 token（qwen3-livetranslate-flash-realtime 文档）。
	lt := func(in, img, out, outAudio float64) map[Meter]float64 {
		return map[Meter]float64{InputAudio: in, InputImage: img, Output: out, OutputAudio: outAudio}
	}
	// 实时版（3.5/3.8）的 response.done 用量里，input_tokens 含固定系统提示的 text_tokens，
	// 官方文档写明这部分「不计费」，所以 Input（普通输入 token）记 0——这是文档给的价，不是缺价补 0。
	// 出处：https://help.aliyun.com/zh/model-studio/live-translator-server-events（response.usage.input_tokens_details）。
	ltRT := func(in, img, out, outAudio float64) map[Meter]float64 {
		r := lt(in, img, out, outAudio)
		r[Input] = 0
		return r
	}
	liveTranslate := Model{
		Kind: KindTranslate, Realtime: true, Input: []string{Audio, Image}, Output: []string{Text, Audio},
		Context: 53248, MaxInput: 49152, MaxOutput: 4096,
	}
	m := liveTranslate
	m.ID, m.Name, m.Note = "qwen3.8-livetranslate-flash-realtime", "Qwen3.8 LiveTranslate Flash Realtime",
		"输入 16 kHz PCM（也可 Opus），译音输出 24 kHz PCM。"
	add(aliBoth(m,
		aliCN(ltRT(40, 3.3, 100, 160), aliFreeCN+"100 万 token（90 天）。音频按输入 7 token/秒、输出 12.5 token/秒折算。"),
		aliIntl(ltRT(7.5, 0.55, 20, 30), aliFreeIntl+"1M tokens (90 days).")))
	m = liveTranslate
	m.ID, m.Name = "qwen3.5-livetranslate-flash-realtime", "Qwen3.5 LiveTranslate Flash Realtime"
	add(aliBoth(m,
		aliCN(ltRT(40, 3.3, 100, 160), "无免费额度。等同 qwen3.5-livetranslate-flash-realtime-2026-05-19。"),
		aliIntl(ltRT(7.5, 0.55, 20, 30), "No free quota.")))
	add(aliBoth(Model{
		ID: "qwen3-livetranslate-flash", Name: "Qwen3 LiveTranslate Flash", Kind: KindTranslate,
		Input: []string{Audio, Image}, Output: []string{Text, Audio}, Note: "非实时（音视频文件翻译）。" + aliSunset,
	},
		aliCN(lt(10, 4, 10, 40), aliFreeCN+"100 万 token（仅无日期别名）。"),
		aliIntl(lt(1.577, 0.631, 1.577, 6.308), aliFreeIntl+"1M tokens (alias only).")))

	// ---- 实时语音识别：按输入音频秒数计费，输出不计费 ----
	asr := func(id, name, note string, cn, intl float64) []Model {
		m := Model{ID: id, Name: name, Kind: KindASR, Realtime: true, Input: []string{Audio}, Output: []string{Text}, Note: note}
		var ip *Price
		if intl > 0 {
			ip = aliIntl(map[Meter]float64{InputAudioSecond: intl}, aliFreeIntl+"36,000 s.")
		}
		return aliBoth(m, aliCN(map[Meter]float64{InputAudioSecond: cn}, aliFreeCN+"36,000 秒。"), ip)
	}
	add(asr("qwen3-asr-flash-realtime", "Qwen3 ASR Flash Realtime", "输入 PCM/Opus，8 或 16 kHz。"+aliSunset, 0.00033, 0.00009))
	add(asr("fun-asr-realtime", "Fun-ASR Realtime", "输入任意采样率。", 0.00033, 0.00009))
	add(asr("paraformer-realtime-v2", "Paraformer Realtime v2", "输入任意采样率。免费额度每月 1 日发放。", 0.00024, 0))
	add(asr("paraformer-realtime-8k-v2", "Paraformer Realtime 8k v2", "输入 8 kHz。免费额度每月 1 日发放。", 0.00024, 0))
	add(asr("fun-asr-flash-8k-realtime", "Fun-ASR Flash 8k Realtime", "输入 8 kHz。等同 fun-asr-flash-8k-realtime-2026-01-28。", 0.00022, 0))
	add(asr("qwen-audio-3.0-asr-flash-streaming", "Qwen-Audio 3.0 ASR Flash Streaming", "", 0.00033, 0.00009))
	for _, id := range []string{"fun-asr-realtime-2026-02-28", "fun-asr-mtl-realtime-2025-12-10"} {
		ms := asr(id, "", "快照版本，无免费额度。", 0.00033, 0)
		ms[0].Price.Note = "无免费额度。"
		add(ms)
	}
	add(aliBoth(Model{
		ID: "qwen-audio-3.1-asr-flash-streaming", Name: "Qwen-Audio 3.1 ASR Flash Streaming",
		Kind: KindASR, Realtime: true, Input: []string{Audio}, Output: []string{Text}, Note: "按输入、输出 token 计费。",
	},
		aliCN(map[Meter]float64{Input: 6, Output: 4.5}, aliFreeCN+"100 万 token。"),
		aliIntl(map[Meter]float64{Input: 0.93, Output: 0.70}, aliFreeIntl+"1M tokens.")))

	// ---- 整段语音识别（非实时）----
	// qwen-audio-3.1-asr-flash：按输入、输出 token 计费（2026-12-11 在两张计价页和模型页
	// https://help.aliyun.com/zh/model-studio/qwen-audio-3-1-asr-flash、
	// https://www.alibabacloud.com/help/en/model-studio/qwen-audio-3-1-asr-flash 核对）。
	// 计价页写「仅北京有免费额度」。
	ws := Model{ID: "qwen-audio-3.1-asr-flash", Name: "Qwen-Audio 3.1 ASR Flash", Kind: KindASR,
		Input: []string{Audio}, Output: []string{Text}, Note: "整段识别（同步接口）。按输入、输出 token 计费，响应里另给音频秒数。"}
	cn := aliCN(map[Meter]float64{Input: 0.8, Output: 2.7}, aliFreeCN+"100 万 token（90 天）。")
	cn.Checked = "2026-12-11"
	intl := aliIntl(map[Meter]float64{Input: 0.15, Output: 0.47}, "No free quota (pricing page: free quota is Beijing only).")
	intl.Checked, intl.Ref = "2026-12-11", "https://www.alibabacloud.com/help/en/model-studio/qwen-audio-3-1-asr-flash" // 美元价在英文模型页上读到
	add(aliBoth(ws, cn, intl))

	// ---- Google Gemini 转写（2026-12-10 发布，models.dev / LiteLLM 还没有）----
	// 模型页的付费价，每百万 token（美元）；输入只有音频，所以 input 和 input_audio 同价，driver 报不报音频细分都算得对。
	// 免费层不收费。https://ai.google.dev/gemini-api/docs/models/gemini-transcribe-live-1、…/gemini-transcribe-1（2026-12-11 取）
	gt := func(id, name string, rt bool, in, out float64, ctx, maxOut int64, note string) Model {
		return Model{Provider: "google", ID: id, Name: name, Kind: KindASR, Realtime: rt, Input: []string{Audio}, Output: []string{Text},
			MaxInput: ctx, MaxOutput: maxOut, Released: "2026-12-10", Note: note,
			Price: &Price{Currency: "USD", Rates: map[Meter]float64{Input: in, InputAudio: in, Output: out}, Source: "vox",
				Ref: "https://ai.google.dev/gemini-api/docs/models/" + id, Checked: "2026-12-11", Note: "Free tier: free of charge."}}
	}
	s = append(s,
		gt("gemini-transcribe-live-1", "Gemini Transcribe Live 1", true, 2.5, 15, 32768, 8192, "Live API 流式转写，单次会话最长 10 分钟。"),
		gt("gemini-transcribe-1", "Gemini Transcribe 1", false, 1.25, 7.5, 1048576, 262144, "整段转写（Interactions API），最长 8 小时；分说话人时最长 15 分钟。"))

	// ---- 实时语音合成：按输入字符计费（每万字符 x 元 → 每 100 万字符 100x 元），输出不计费 ----
	tts := func(id, name, note string, cnPer10k, intlPer10k float64, cnNote, intlNote string) []Model {
		m := Model{ID: id, Name: name, Kind: KindTTS, Realtime: true, Input: []string{Text}, Output: []string{Audio},
			Note: "一个汉字计 2 字符。" + note}
		var ip *Price
		if intlPer10k > 0 {
			ip = aliIntl(map[Meter]float64{InputChar: round(intlPer10k * 100)}, intlNote)
		}
		return aliBoth(m, aliCN(map[Meter]float64{InputChar: round(cnPer10k * 100)}, cnNote), ip)
	}
	add(tts("qwen3-tts-flash-realtime", "Qwen3 TTS Flash Realtime", "输出 8/16/24（默认）/48 kHz，pcm/wav/mp3/opus。"+aliSunset,
		1, 0.13, aliFreeCN+"1 万字符（限 2025-11-13 后开通的账号）。", aliFreeIntl+"10,000 chars (accounts activated after 2025-11-13)."))
	add(tts("cosyvoice-v3-flash", "CosyVoice v3 Flash", "", 1, 0.13, "无免费额度。", aliFreeIntl+"10,000 chars."))
	add(tts("cosyvoice-v3-plus", "CosyVoice v3 Plus", aliSunset, 2, 0.26, "无免费额度。", aliFreeIntl+"10,000 chars."))
	add(tts("cosyvoice-v2", "CosyVoice v2", "", 2, 0, "无免费额度。", ""))
	add(tts("cosyvoice-v3.5-plus", "CosyVoice v3.5 Plus", "", 1.5, 0, aliFreeCN+"1 万字符。", ""))
	add(tts("cosyvoice-v3.5-flash", "CosyVoice v3.5 Flash", "", 0.8, 0, aliFreeCN+"1 万字符。", ""))

	// ---- 实时全模态对话（Omni-Realtime / Qwen-Audio-Realtime）----
	// 计价列：输入文本(/图片/视频) / 输入音频 / 输出文本 / 输出音频，每百万 token。
	// Omni 的图片、视频输入与文本同价，都记在 input。
	omni := func(in, inAudio, out, outAudio float64) map[Meter]float64 {
		return map[Meter]float64{Input: in, InputAudio: inAudio, Output: out, OutputAudio: outAudio}
	}
	omniModel := Model{Kind: KindChat, Realtime: true, Input: []string{Text, Image, Video, Audio}, Output: []string{Text, Audio}}
	m = omniModel
	m.ID, m.Name, m.MaxInput = "qwen3.8-omni-flash-realtime", "Qwen3.8 Omni Flash Realtime", 196608
	m.Note = "输出语音时音频和对应文本分别计费。单次会话最长 120 分钟。"
	add(aliBoth(m, aliCN(omni(1.5, 6, 4.5, 12), aliFreeCN+"100 万 token。"), aliIntl(omni(0.23, 0.93, 0.70, 1.87), aliFreeIntl+"1M tokens.")))
	m = omniModel
	m.ID, m.Name = "qwen3.5-omni-plus-realtime", "Qwen3.5 Omni Plus Realtime"
	m.Note = "输出语音时只对音频计费，对应文本不计费。输入/输出 8/16/24/48 kHz 可配（默认入 16k、出 24k）。"
	add(aliBoth(m, aliCN(omni(10, 80, 60, 300), aliFreeCN+"100 万 token（仅无日期别名）。"), aliIntl(omni(2.1, 16.5, 12.4, 62), aliFreeIntl+"1M tokens (alias only).")))
	m.ID, m.Name = "qwen3.5-omni-flash-realtime", "Qwen3.5 Omni Flash Realtime"
	add(aliBoth(m, aliCN(omni(3.3, 27, 20, 107), "无免费额度。"), aliIntl(omni(0.55, 4.5, 3.3, 17.7), "No free quota.")))

	audioRT := Model{Kind: KindChat, Realtime: true, Input: []string{Text, Audio}, Output: []string{Text, Audio}}
	for _, v := range []struct {
		id, name   string
		cn, intl   map[Meter]float64
		cnN, intlN string
	}{
		{"qwen-audio-3.1-realtime-plus", "Qwen-Audio 3.1 Realtime Plus", omni(5, 40, 40, 150), omni(0.8, 6.4, 6.4, 24), aliFreeCN + "100 万 token。", aliFreeIntl + "1M tokens."},
		{"qwen-audio-3.1-realtime-flash", "Qwen-Audio 3.1 Realtime Flash", omni(1.5, 6, 4.5, 12), omni(0.23, 0.93, 0.7, 1.87), aliFreeCN + "100 万 token。", aliFreeIntl + "1M tokens."},
		{"qwen-audio-3.0-realtime-plus", "Qwen-Audio 3.0 Realtime Plus", omni(5, 40, 40, 150), omni(0.8, 6.4, 6.4, 24), "无免费额度。", "No free quota."},
		{"qwen-audio-3.0-realtime-flash", "Qwen-Audio 3.0 Realtime Flash", omni(1.5, 6, 4.5, 12), omni(0.23, 0.93, 0.7, 1.87), "无免费额度。", "No free quota."},
	} {
		m := audioRT
		m.ID, m.Name = v.id, v.name
		add(aliBoth(m, aliCN(v.cn, v.cnN), aliIntl(v.intl, v.intlN)))
	}
	m = audioRT
	m.ID, m.Name = "qwen-audio-3.1-live", "Qwen-Audio 3.1 Live"
	m.Note = "按会话时长计费，单次至少 3 秒，静音/空闲也计入；后台调用的模型按其 token 用量另计。"
	add(aliBoth(m, aliCN(map[Meter]float64{SessionSecond: 0.00333}, aliFreeCN+"36,000 秒。"),
		aliIntl(map[Meter]float64{SessionSecond: 0.00071}, aliFreeIntl+"36,000 s.")))

	// ---- 已下线（2026-10-10），官方计价页已无条目：价格未核实 ----
	gone := "已于 2026-10-10 下线，现行官方计价页无条目，价格未核实。"
	add(aliGone(Model{ID: "qwen3-livetranslate-flash-realtime", Kind: KindTranslate, Realtime: true,
		Input: []string{Audio, Image}, Output: []string{Text, Audio}}, gone+"后继：qwen3.5/3.8-livetranslate-flash-realtime。", nil))
	add(aliGone(Model{ID: "qwen-omni-turbo-realtime", Kind: KindChat, Realtime: true,
		Input: []string{Text, Image, Audio}, Output: []string{Text, Audio}}, gone, nil))
	add(aliGone(Model{ID: "qwen3-omni-flash-realtime", Kind: KindChat, Realtime: true,
		Input: []string{Text, Image, Audio}, Output: []string{Text, Audio}}, gone+"（快照 -2025-09-15 仍在售但计价分项复杂，未收。）", nil))
	add(aliGone(Model{ID: "qwen-tts-realtime", Kind: KindTTS, Realtime: true,
		Input: []string{Text}, Output: []string{Audio}}, gone, nil))
	gummy := gone + "0.00015 元/秒 只见于搜索引擎摘要，未在官方页面核实。"
	add(aliGone(Model{ID: "gummy-realtime-v1", Kind: KindTranslate, Realtime: true,
		Input: []string{Audio}, Output: []string{Text}}, gummy, map[Meter]float64{InputAudioSecond: 0.00015}))
	add(aliGone(Model{ID: "gummy-chat-v1", Kind: KindTranslate, Realtime: true,
		Input: []string{Audio}, Output: []string{Text}}, gummy, map[Meter]float64{InputAudioSecond: 0.00015}))

	return s
}
