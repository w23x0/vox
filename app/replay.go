package main

import (
	"fmt"
	"log"
	"time"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
)

// replayLead 是 App 启动到开始回放之间的等待：主窗口要先把悬浮窗设置推过去、悬浮窗页面要加载完，
// 否则开头几条快照没人收。录制里第一条快照一般也在几秒之后，这点等待不影响观看。
const replayLead = 2 * time.Second

// replay 按录制里的时间把快照当成流水线输出推出去（开发参数 -replay）。
// 走的是和真流水线同一个出口（Wails 事件 + VRChat），所以悬浮窗看到的和实时使用时一样；不录制（-record 录的是真流水线）。
func (s *VoxService) replay(snaps []captionfeed.Snapshot, loop bool) {
	time.Sleep(replayLead)
	for round := 1; ; round++ {
		start := time.Now()
		for _, sn := range snaps {
			if d := time.Duration(sn.T)*time.Millisecond - time.Since(start); d > 0 {
				time.Sleep(d)
			}
			id, ref := sn.ID, sn.Ref
			if round > 1 { // 同一句定稿后不会再来同 ID 的快照：重放时换个 ID，当成新的句子
				id = fmt.Sprintf("r%d-%s", round, id)
				if ref != "" {
					ref = fmt.Sprintf("r%d-%s", round, ref)
				}
			}
			c := pipeline.Caption{
				Kind:    pipeline.Kind(sn.Stream),
				Caption: contract.Caption{Role: sn.Role, ID: id, Ref: ref, Text: sn.Text, Final: sn.Final},
			}
			s.feedVRChat(c)
			s.app.Event.Emit(eventCaption, c)
		}
		log.Printf("-replay：第 %d 遍放完（%d 条快照）", round, len(snaps))
		if !loop {
			return
		}
		time.Sleep(3 * time.Second)
	}
}
