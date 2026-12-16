package routing

import (
	"strings"
	"testing"
)

func TestNoRouteWithoutCandidates(t *testing.T) {
	d, paths := options()
	// 只有原声，没有通向接收者的通道或转换为目标语种的模型。
	n := Network{Inputs: []Input{paths[0].Input}}
	got, err := n.Plan(d, nil)
	if err != ErrNoRoute || got.Index != -1 || len(got.Paths) != 0 ||
		!strings.Contains(got.Reason, "连成") || strings.Contains(got.Reason, "授权") {
		t.Fatalf("没有形成候选路径时得到 %q，错误 %v", got.Reason, err)
	}
}

func TestNoRouteSummarizesLocalExclusions(t *testing.T) {
	src := Source{Session: "private-session", Origin: "private-origin", Track: "private-track", Speaker: "private-speaker", Utterance: "private-utterance"}
	d := Demand{Source: src, Receiver: "private-receiver", Want: Info{Kind: Text, Language: "private-language"}}
	in := Original(src, voice)
	in.ID = "private-input\n正文"
	h := Hop{ID: "private-channel", From: src.Origin, To: d.Receiver, Supports: Voice, Allowed: Voice}
	m := Model{At: d.Receiver, Name: "private-model", Input: voice, Output: d.Want, Payment: Own, Available: true, Authorized: true}
	path := func() Path { return Path{Input: in, Steps: []Step{h, m}} }
	valid := path()
	m.AtLimit = true
	limited := path()
	m.Authorized = false
	denied := path()
	h.Allowed = 0
	blocked := path()

	paths := []Path{limited, blocked, limited, denied, blocked}
	const want = "候选路径均被排除，模型并发或用量已达上限、未授权传送这类信息、调用或额度未获授权"
	got, err := Choose(d, paths, nil)
	if err != ErrNoRoute || got.Index != -1 || len(got.Paths) != len(paths) || got.Reason != want {
		t.Fatalf("排除原因应按首次出现的顺序去重且不含私密信息，得到 %q，错误 %v", got.Reason, err)
	}
	// 第四种原因只留在逐条评估中，不能因摘要截断而丢掉。
	got, err = Choose(d, append(paths, valid), Samples{valid.ID(): sample(5, 1)})
	if err != ErrNoRoute || got.Reason != want+"等" || got.Paths[len(paths)].Excluded != "端到端样本无效" {
		t.Fatalf("截断后得到 %q，错误 %v", got.Reason, err)
	}
	got, err = Choose(d, append(paths, valid), nil)
	if err != nil || got.Index != len(paths) || !strings.Contains(got.Reason, valid.String()) {
		t.Fatalf("存在可行路径时应保留原选路依据，错误 %v", err)
	}
}
