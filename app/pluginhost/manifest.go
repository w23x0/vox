// Package pluginhost 管独立运行的插件：插件目录和清单、安装（本地文件夹 / 一个地址）、启动、停止、崩溃后的状态。
//
// 一个插件就是一个文件夹，根上有清单 plugin.json，可执行文件也在文件夹里。外壳启动它时把本机接口的地址、
// 令牌和用户填的设置放进环境变量，插件自己连本机插件接口（app/pluginapi）干活。设置变了就重启插件。
// 崩溃不自动拉起，状态和最后几行输出显示给用户。文档：docs/dev/plugins.md。
package pluginhost

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ManifestFile 是插件文件夹根上的清单文件名。
const ManifestFile = "plugin.json"

// Manifest 是插件清单。
type Manifest struct {
	ID          string    `json:"id"`                    // 小写字母、数字、连字符，也是安装后的文件夹名
	Name        string    `json:"name"`                  // 给人看的名字
	Version     string    `json:"version"`               // 版本，只显示
	Description string    `json:"description,omitempty"` // 一句话说明
	Exec        string    `json:"exec"`                  // 可执行文件，相对插件文件夹
	Settings    []Setting `json:"settings,omitempty"`    // 需要用户填的设置项，外壳按它渲染表单
	// Page 是插件自带的设置页（以 / 开头的路径）：表单渲染不了的界面由插件自己在本机起页面，外壳在插件设置里内嵌显示。
	// 插件要在环境变量 VOX_PLUGIN_PAGE_ADDR 给的地址上提供它，并用 VOX_PLUGIN_PAGE_KEY 校验页面发来的请求。空 = 没有。
	Page string `json:"page,omitempty"`
}

// Setting 是一个设置项。
type Setting struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Type    string `json:"type"` // "string" | "number" | "bool"
	Default any    `json:"default,omitempty"`
	Help    string `json:"help,omitempty"` // 设置项下面的一行说明
}

var (
	idPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	keyPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,40}$`)
)

// ReadManifest 读并校验 dir 里的清单。不认识的字段报错（拼错了字段名不会被悄悄忽略）。
func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return m, fmt.Errorf("读不到清单：%w", err)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		return m, fmt.Errorf("%s 格式不对：%w", ManifestFile, err)
	}
	for i := range m.Settings { // json.Number → float64，和用户设置值的类型一致
		if n, ok := m.Settings[i].Default.(json.Number); ok {
			f, err := n.Float64()
			if err != nil {
				return m, fmt.Errorf("设置项 %s 的默认值：%w", m.Settings[i].Key, err)
			}
			m.Settings[i].Default = f
		}
	}
	return m, m.validate(dir)
}

func (m Manifest) validate(dir string) error {
	switch {
	case !idPattern.MatchString(m.ID):
		return fmt.Errorf("清单的 id %q 不合法：只能用小写字母、数字和连字符，最长 40 个字符", m.ID)
	case strings.TrimSpace(m.Name) == "":
		return errors.New("清单缺少 name")
	case m.Exec == "":
		return errors.New("清单缺少 exec（可执行文件）")
	case filepath.IsAbs(m.Exec) || !filepath.IsLocal(m.Exec):
		return fmt.Errorf("exec %q 必须是插件文件夹里的相对路径", m.Exec)
	case m.Page != "" && (!strings.HasPrefix(m.Page, "/") || strings.HasPrefix(m.Page, "//") || strings.ContainsAny(m.Page, "#\\ ")):
		return fmt.Errorf("page %q 要是以 / 开头的路径（比如 \"/\"）", m.Page)
	}
	st, err := os.Stat(filepath.Join(dir, m.Exec))
	if err != nil {
		return fmt.Errorf("找不到可执行文件 %s：%w", m.Exec, err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s 不是可执行文件", m.Exec)
	}
	seen := map[string]bool{}
	for _, s := range m.Settings {
		if !keyPattern.MatchString(s.Key) {
			return fmt.Errorf("设置项 key %q 不合法", s.Key)
		}
		if seen[s.Key] {
			return fmt.Errorf("设置项 %s 重复", s.Key)
		}
		seen[s.Key] = true
		if s.Default != nil {
			if err := checkValue(s, s.Default); err != nil {
				return fmt.Errorf("设置项 %s 的默认值：%w", s.Key, err)
			}
		} else if s.Type != "string" && s.Type != "number" && s.Type != "bool" {
			return fmt.Errorf("设置项 %s 的类型 %q 不支持（只有 string / number / bool）", s.Key, s.Type)
		}
	}
	return nil
}

// checkValue 检查一个设置值的类型。
func checkValue(s Setting, v any) error {
	ok := false
	switch s.Type {
	case "string":
		_, ok = v.(string)
	case "number":
		_, ok = v.(float64)
	case "bool":
		_, ok = v.(bool)
	default:
		return fmt.Errorf("类型 %q 不支持（只有 string / number / bool）", s.Type)
	}
	if !ok {
		return fmt.Errorf("应该是 %s，得到 %T", s.Type, v)
	}
	return nil
}

// Values 把用户存的设置值和清单的默认值合起来：类型不对或清单里没有的键丢掉（插件升级改了设置项时会遇到），
// 没填的取默认值，没有默认值的取该类型的零值。
func (m Manifest) Values(saved map[string]any) map[string]any {
	out := make(map[string]any, len(m.Settings))
	for _, s := range m.Settings {
		if v, ok := saved[s.Key]; ok && checkValue(s, v) == nil {
			out[s.Key] = v
			continue
		}
		switch {
		case s.Default != nil:
			out[s.Key] = s.Default
		case s.Type == "string":
			out[s.Key] = ""
		case s.Type == "number":
			out[s.Key] = float64(0)
		default:
			out[s.Key] = false
		}
	}
	return out
}

// CheckValues 检查用户要存的设置：每个键都要在清单里、类型对。
func (m Manifest) CheckValues(v map[string]any) error {
	byKey := map[string]Setting{}
	for _, s := range m.Settings {
		byKey[s.Key] = s
	}
	for k, x := range v {
		s, ok := byKey[k]
		if !ok {
			return fmt.Errorf("插件 %s 没有设置项 %s", m.ID, k)
		}
		if err := checkValue(s, x); err != nil {
			return fmt.Errorf("%s：%w", s.Label, err)
		}
	}
	return nil
}
