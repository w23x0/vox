package pipeline

// Language 是界面上的一种语言。
type Language struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// Languages 是 App 认得的语种显示名，和厂商无关：哪个模型支持哪些语种由内核（模型的 LiveTranslate）说了算，
// 这张表只负责把代码翻成中文名，并在模型「没有官方语种列表」时给界面一份可选的常用语种。
// 模型报上来的代码不在表里时，界面直接显示代码。
var Languages = []Language{
	{"zh", "中文"}, {"en", "英语"}, {"ja", "日语"}, {"ko", "韩语"}, {"yue", "粤语"},
	{"fr", "法语"}, {"de", "德语"}, {"es", "西班牙语"}, {"pt", "葡萄牙语"}, {"it", "意大利语"},
	{"ru", "俄语"}, {"ar", "阿拉伯语"}, {"th", "泰语"}, {"vi", "越南语"}, {"id", "印度尼西亚语"},
	{"ms", "马来语"}, {"fil", "菲律宾语"}, {"tr", "土耳其语"}, {"hi", "印地语"}, {"ur", "乌尔都语"},
	{"bn", "孟加拉语"}, {"ta", "泰米尔语"}, {"fa", "波斯语"}, {"he", "希伯来语"}, {"nl", "荷兰语"},
	{"pl", "波兰语"}, {"cs", "捷克语"}, {"sk", "斯洛伐克语"}, {"uk", "乌克兰语"}, {"el", "希腊语"},
	{"ro", "罗马尼亚语"}, {"hu", "匈牙利语"}, {"bg", "保加利亚语"}, {"sv", "瑞典语"}, {"da", "丹麦语"},
	{"nb", "挪威语"}, {"fi", "芬兰语"}, {"is", "冰岛语"},
}

// LanguageName 返回语种的显示名，不认识就原样返回代码。
func LanguageName(code string) string {
	if code == "" || code == "auto" {
		return "自动识别"
	}
	for _, l := range Languages {
		if l.Code == code {
			return l.Name
		}
	}
	return code
}
