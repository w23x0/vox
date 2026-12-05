package pipeline

import "slices"

// Language 是界面上可选的一种语言。
type Language struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// TargetLanguages 是支持"译文 + 译音"输出的语种（百炼实时翻译文档「支持的语种」表，2026-11）。
// 只输出文本的另外 31 种不放进来：两条流水线都要播放译音。
var TargetLanguages = []Language{
	{"zh", "中文"}, {"en", "英语"}, {"ja", "日语"}, {"ko", "韩语"}, {"fr", "法语"}, {"de", "德语"},
	{"es", "西班牙语"}, {"pt", "葡萄牙语"}, {"it", "意大利语"}, {"ru", "俄语"}, {"ar", "阿拉伯语"},
	{"th", "泰语"}, {"vi", "越南语"}, {"id", "印度尼西亚语"}, {"ms", "马来语"}, {"fil", "菲律宾语"},
	{"tr", "土耳其语"}, {"hi", "印地语"}, {"ur", "乌尔都语"}, {"fa", "波斯语"}, {"he", "希伯来语"},
	{"nl", "荷兰语"}, {"pl", "波兰语"}, {"cs", "捷克语"}, {"sv", "瑞典语"}, {"da", "丹麦语"},
	{"nb", "挪威语"}, {"fi", "芬兰语"}, {"is", "冰岛语"},
}

// SourceLanguages 是可指定的源语种。"auto" 走 3.8 模型自动识别；其余走 3.5 模型。
var SourceLanguages = slices.Concat([]Language{{"auto", "自动识别"}}, TargetLanguages, []Language{{"yue", "粤语"}})
