package main

// 本机是收字方 B：名单里允许送字的机器把它说的话推过来（它自己推、托付中继推，或把声音交给本机调），
// 这里把字幕快照交给前端，按说话人显示。放行已在节点入口按名单上的「可以给我送字」过了。

import (
	"encoding/json"
	"log"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/nodegw"
)

// inbox 是节点入口的 Inbox。只认字幕快照（CodecCaption）；别的文本帧和控制帧不显示。
func (s *VoxService) inbox(in nodegw.Inbound) (func(contract.Frame) error, func(error)) {
	from := ""
	if s.api.node != nil {
		from = s.api.node.Name(in.From)
	}
	if from == "" {
		from = in.From[:min(len(in.From), 8)]
	}
	return func(f contract.Frame) error {
			if f.Kind != contract.KindText || f.Codec != contract.CodecCaption {
				return nil
			}
			var c contract.Caption
			if json.Unmarshal(f.Data, &c) != nil {
				return nil
			}
			s.app.Event.Emit(eventCaption, pipeline.Caption{Kind: pipeline.Remote, Caption: c, From: from, Peer: in.From})
			return nil
		}, func(err error) {
			if err != nil {
				log.Printf("%s 推过来的字中断：%v", from, err)
			}
		}
}
