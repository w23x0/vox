package main

import (
	"testing"

	"github.com/w23x0/Vox/gateway/flowgw"
)

func TestFlowEndReason(t *testing.T) {
	const local = "候选路径均被排除，未授权传送这类信息"
	for _, tc := range []struct{ code, selection, want string }{
		{"no_route", local, local},
		{"no_route", "", "no_route"},
		{"offline", "", "offline"},
		{"unavailable", "private-path", "unavailable"},
		{"no_route\n正文\x1b[31mvt1.private", "", "原因未知"},
		{"", "", "原因未知"},
	} {
		e := flowgw.Event{Kind: flowgw.Ended, Reason: tc.code, SelectionReason: tc.selection}
		if got := flowEndReason(e); got != tc.want {
			t.Errorf("结束原因应为 %q，得到 %q", tc.want, got)
		}
	}
}
