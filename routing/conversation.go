package routing

// 双人协作的四种执行位置和传输方式。Game 也可单独使用，不要求发声者有 Vox。
const (
	Game      = "game"      // 听者用已收到的游戏语音翻译
	Direct    = "direct"    // 发声者通过已连通的直连通道发送字幕
	Relay     = "relay"     // 发声者通过服务端转发字幕
	Translate = "translate" // 服务端收原声，按约定额度翻译并送达
)

// Local 表示一个已按目标语种检查过的本机模型。不向对方透露密钥、厂商配置或插件列表。
type Local struct {
	Available  bool
	Authorized bool
	Elapsed    Timing
}

// Samples 是同一路线、同一模型和通道条件下，接收端记录的近期端到端耗时。
// 没有可靠起点的路线应留空。调用方切换来源、模型或网络后需丢弃旧样本。
type Samples struct{ Game, Direct, Relay, Translate Timing }

func (s Samples) Valid() bool {
	return s.Game.Valid() && s.Direct.Valid() && s.Relay.Valid() && s.Translate.Valid()
}

// Listener 描述听者这次可以取得和愿意接收的内容。
// GameTrack 只有在能确认对应发声者同一份输入时才填相同标识。
type Listener struct {
	GameTrack     string
	GameSpeaker   string // 已知时用双方都能核对的来源 ID
	GameUtterance string
	GameDelay     Delay
	Model         Local
	Direct        bool
	Receive       bool  // 愿意从服务端接收译文
	Downlink      Delay // 服务端到听者的字幕
	Observed      Samples
}

// Speaker 区分已有译文、愿意自己翻译、允许发字幕、允许把原声交给服务端。
// Direct 只在已经连通、能传字幕且两端都许可时使用。
type Speaker struct {
	ID           string // 应用知道的说话人标识，可以未知
	Utterance    string // 应用提供的原始发言标识，可以未知
	Model        Local
	Existing     bool
	SendCaptions bool
	SendVoice    bool
	Direct       bool
	DirectDelay  Delay
	TextUplink   Delay
	VoiceUplink  Delay
}

// ServiceOffer 由服务端按本次授权和当前可用额度给出。只有协商权限时，传输能力均为零。
type ServiceOffer struct {
	ID                 string
	Receivable         bool // 已有匹配的、获准的字幕接收端
	Relay              bool
	RelayAllowed       bool
	Translate          bool
	TranslationAllowed bool
	AtLimit            bool
	Profile            string
	Payment            Payment
	Elapsed            Timing
}

// Candidates 只列当前支持的有限路线。游戏语音独立存在，不因协作选路启动或停止。
// 本机已有目标译文时只考虑把它送达，避免同一需求再委托另一个模型。
func Candidates(d Demand, a Speaker, b Listener, s ServiceOffer) []Path {
	from, to := d.Source.Origin, d.Receiver
	path := func(id string, elapsed Timing) Path {
		return Path{ID: id, Source: d.Source, Language: d.Language, Elapsed: elapsed}
	}
	local := func(at string, m Local) *Model {
		return &Model{At: at, Name: "local", Payment: Own, Available: m.Available, Authorized: m.Authorized}
	}
	hop := func(from, to string, content Content, supported, allowed bool, delay Delay) Hop {
		h := Hop{From: from, To: to, Delay: delay}
		if supported {
			h.Supports = content
		}
		if allowed {
			h.Allowed = content
		}
		return h
	}
	game := path(Game, b.Model.Elapsed)
	game.Source.Track = b.GameTrack
	game.Source.Speaker = b.GameSpeaker
	game.Source.Utterance = b.GameUtterance
	game.Observed = b.Observed.Game
	game.Voice = []Hop{hop(from, to, Voice, b.GameTrack != "", true, b.GameDelay)}
	game.Model = local(to, b.Model)

	direct := path(Direct, a.Model.Elapsed)
	direct.Observed = b.Observed.Direct
	direct.Text = []Hop{hop(from, to, Captions, a.Direct && b.Direct, a.SendCaptions, a.DirectDelay)}
	relay := path(Relay, a.Model.Elapsed)
	relay.Observed = b.Observed.Relay
	downstream := hop(s.ID, to, Captions, s.Receivable, b.Receive, b.Downlink)
	relay.Text = []Hop{hop(from, s.ID, Captions, s.Relay, a.SendCaptions && s.RelayAllowed, a.TextUplink), downstream}
	if a.Existing {
		return []Path{direct, relay}
	}
	direct.Model = local(from, a.Model)
	relay.Model = local(from, a.Model)

	server := path(Translate, s.Elapsed)
	server.Observed = b.Observed.Translate
	server.Voice = []Hop{hop(from, s.ID, Voice, s.Translate, a.SendVoice && s.TranslationAllowed, a.VoiceUplink)}
	server.Model = &Model{At: s.ID, Name: s.Profile, Payment: s.Payment, Available: s.Translate, Authorized: s.TranslationAllowed, AtLimit: s.AtLimit}
	server.Text = []Hop{downstream}
	return []Path{game, direct, relay, server}
}
