package captionstyle

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestDefaultIsNormal(t *testing.T) {
	d := Default()
	if n := d.Normalize(); !reflect.DeepEqual(n, d.Normalize().Normalize()) {
		t.Fatal("Normalize 不幂等")
	}
	if d.Preset != DefaultPreset || len(d.Zones) == 0 {
		t.Fatalf("默认样式没带上默认预设：%+v", d)
	}
}

func TestZeroBecomesDefault(t *testing.T) {
	if got := (Style{}).Normalize(); !reflect.DeepEqual(got, Default().Normalize()) {
		t.Fatalf("零值应得到默认样式，得到 %+v", got)
	}
}

// 预设里的枚举取值必须都合法：Normalize 不应改动它们（只会补上没用到的数值字段）。
func TestPresetsValid(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range Presets() {
		if seen[p.ID] || p.ID == "" || p.Name == "" || p.Scene == "" {
			t.Fatalf("预设 %q：ID 重复或缺名字/场景", p.ID)
		}
		seen[p.ID] = true
		s := Default().WithPreset(p.ID)
		n := s.Normalize()
		for i, z := range s.Zones {
			nz := n.Zones[i]
			if z.Show != nz.Show || z.Unit != nz.Unit || z.V != nz.V || z.H != nz.H || (z.Arrange != "" && z.Arrange != nz.Arrange) || (z.Reveal != "" && z.Reveal != nz.Reveal) {
				t.Errorf("预设 %s 区域 %d 有非法取值：%+v → %+v", p.ID, i, z, nz)
			}
			if !reflect.DeepEqual(z.Labels, nz.Labels) || !reflect.DeepEqual(z.Tints, nz.Tints) || !reflect.DeepEqual(z.Sides, nz.Sides) {
				t.Errorf("预设 %s 区域 %d 的按路设置被丢掉", p.ID, i)
			}
		}
		m, nm := s.Motion, n.Motion
		if m.Pace.Mode != nm.Pace.Mode || m.Reveal != nm.Reveal || m.Revise != nm.Revise || m.Lift != nm.Lift || m.Exit.Style != nm.Exit.Style {
			t.Errorf("预设 %s 动态有非法取值：%+v → %+v", p.ID, m, nm)
		}
	}
	if !seen[DefaultPreset] {
		t.Fatal("默认预设不存在")
	}
}

// 预设之间换来换去只换显示行为，外观保留。
func TestWithPresetKeepsLook(t *testing.T) {
	s := Default()
	s.Translation.FontSize = 50
	s.Accent = "#ff0000"
	s = s.WithPreset("chat")
	if s.Translation.FontSize != 50 || s.Accent != "#ff0000" || s.Preset != "chat" || !s.Zones[0].Bubbles {
		t.Fatalf("换预设出错：%+v", s)
	}
	// 返回的是副本：改它不影响预设本身。
	s.Zones[0].Sides["listen"] = "right"
	if Default().WithPreset("chat").Zones[0].Sides["listen"] != "left" {
		t.Fatal("预设被调用方改动")
	}
}

// v1 格式（没有显示行为）：保留外观，换上默认预设。
func TestMigrateV1(t *testing.T) {
	var s Style
	v1 := `{"version":1,"alignment":8,"maxCues":3,"translation":{"fontFamily":"Noto Sans","fontSize":40,"color":"#00ff00","opacity":1,"weight":700}}`
	if err := json.Unmarshal([]byte(v1), &s); err != nil {
		t.Fatal(err)
	}
	n := s.Normalize()
	if n.Version != Version || n.Translation.FontSize != 40 || n.Translation.Color != "#00ff00" || n.Preset != DefaultPreset || len(n.Zones) == 0 {
		t.Fatalf("迁移结果不对：%+v", n)
	}
}

func TestClampBehavior(t *testing.T) {
	s := Default()
	s.Zones = []Zone{{Show: "bogus", Unit: "roll", Lines: 99, Width: 500, Tints: map[string]string{"speak": "blue", "": "#ffffff"}, Pace: &Pace{Mode: "smooth", CPS: -3}}}
	s.Motion.Exit.Hold = -1
	n := s.Normalize()
	z := n.Zones[0]
	if z.Show != "both" || z.Lines != 10 || z.Width != 100 || z.Tints != nil || z.Pace.CPS != 1 || n.Motion.Exit.Hold != 0 {
		t.Fatalf("校正不对：%+v %+v", z, n.Motion)
	}
}
