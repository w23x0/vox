package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// 渠道存在 $XDG_CONFIG_HOME/vox/app-channels.json（权限 0600），和 app-settings.json、app-api.json 放在一起。
// 文件里没有密钥（密钥在旁边的 app-keys.json，见 app/secret.go）。

type file struct {
	Channels []Channel `json:"channels"`
}

// DefaultPath 是渠道文件的位置。
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "app-channels.json"), nil
}

// Load 读渠道文件。文件不存在（第一次用这个版本）时返回 Defaults() 和 fresh=true，由调用方写盘：
// 迁移只做这一次，之后以文件为准（用户删掉的内置渠道不会再冒出来）。
func Load(path string) (chs []Channel, fresh bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Defaults(), true, nil
	}
	if err != nil {
		return nil, false, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, false, fmt.Errorf("%s 内容损坏：%w", path, err)
	}
	for i := range f.Channels {
		f.Channels[i] = f.Channels[i].Normalize()
	}
	if err := Validate(f.Channels); err != nil {
		return nil, false, fmt.Errorf("%s：%w", path, err)
	}
	return f.Channels, false, nil
}

// Save 写渠道文件（先写临时文件再改名，写一半断电不会留下坏文件）。
func Save(path string, chs []Channel) error {
	if chs == nil {
		chs = []Channel{}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(file{Channels: chs}, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
