package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// 配置放在一个目录里（缺省 $XDG_CONFIG_HOME/vox，见 DefaultDir），两个文件，权限都是 0600：
//
//	app-channels.json  渠道：{"channels":[…]}，不含密钥，可以整个交给界面显示
//	app-keys.json      密钥：{"<渠道 ID>": "<密钥>"}
//
// 密钥只存在这个文件里，不用系统钥匙串。文件名沿用以前桌面 App 的，原来填过的配置直接接上。
//
// 坏文件绝不覆盖：读不出来的文件（JSON 坏了、内容不合法）原样留着，读和写都报错，等用户自己修好或挪走；
// 不会因为「读不出来就当没有」把用户的配置冲掉。写入先写同目录的临时文件、落盘后再改名，写一半断电也不留半个文件。
// 密钥文件对同组或其他用户可读时拒绝读出密钥（和 ssh 对私钥的做法一样），请用户 chmod 600；Windows 上不查权限位。
//
// 同一个 Store 的方法可以并发调用；两个进程同时改同一份配置不做协调（后写的赢）。
const (
	channelsFile = "app-channels.json"
	keysFile     = "app-keys.json"
)

// DefaultDir 是配置目录：$XDG_CONFIG_HOME/vox（各系统按 os.UserConfigDir）。
func DefaultDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox"), nil
}

// Store 读写一个配置目录里的渠道和密钥。
type Store struct {
	dir string
	mu  sync.Mutex // 串行化读-改-写（SetKey）
}

// NewStore 用目录 dir 里的配置（目录不存在时第一次写入再建，权限 0700）。
func NewStore(dir string) *Store { return &Store{dir: dir} }

// Dir 返回配置目录。
func (s *Store) Dir() string { return s.dir }

func (s *Store) channelsPath() string { return filepath.Join(s.dir, channelsFile) }
func (s *Store) keysPath() string     { return filepath.Join(s.dir, keysFile) }

type file struct {
	Channels []Channel `json:"channels"`
}

// Load 读渠道。文件不存在（第一次用）时返回 Defaults() 和 fresh=true，要不要写盘由调用方定：
// 写过一次之后以文件为准（用户删掉的内置渠道不会再冒出来）。文件坏了返回错误，不当成第一次。
func (s *Store) Load() (chs []Channel, fresh bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

func (s *Store) load() ([]Channel, bool, error) {
	path := s.channelsPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Defaults(), true, nil
	}
	if err != nil {
		return nil, false, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, false, fmt.Errorf("渠道文件 %s 内容损坏（没有改动它，请修好或挪走）：%w", path, err)
	}
	if f.Channels == nil {
		return nil, false, fmt.Errorf("渠道文件 %s 缺少 channels 数组（空列表请写 []）", path)
	}
	for i := range f.Channels {
		f.Channels[i] = f.Channels[i].Normalize()
	}
	if err := Validate(f.Channels); err != nil {
		return nil, false, fmt.Errorf("渠道文件 %s 内容不对（没有改动它，请修好或挪走）：%w", path, err)
	}
	return f.Channels, false, nil
}

// Save 整理（Normalize）、检查（Validate）后整体写入渠道。不合法的配置不写；已有的渠道文件坏了也不写（不覆盖坏文件）。
// 返回实际写入的渠道。
func (s *Store) Save(chs []Channel) ([]Channel, error) {
	out := make([]Channel, 0, len(chs))
	for _, c := range chs {
		out = append(out, c.Normalize())
	}
	if err := Validate(out); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, _, err := s.load(); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(file{Channels: out}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile(s.channelsPath(), append(b, '\n')); err != nil {
		return nil, err
	}
	return out, nil
}

// Keys 读出各渠道的密钥（渠道 ID → 密钥）。没有密钥文件时返回空表。
// 拿到的密钥只在内存里交给 Build，别打印、别交给界面。
func (s *Store) Keys() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys()
}

func (s *Store) keys() (map[string]string, error) {
	path := s.keysPath()
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 { // Windows 不用 Unix 权限位（读出来总是 0666）
		return nil, fmt.Errorf("密钥文件 %s 的权限是 %#o，别的用户也能读；请执行 chmod 600 %s", path, fi.Mode().Perm(), path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var keys map[string]string
	if err := json.Unmarshal(b, &keys); err != nil || keys == nil {
		// 不带 err 原文：JSON 错误信息里可能夹着密钥片段
		return nil, fmt.Errorf("密钥文件 %s 格式不对（没有改动它，请修好或挪走）", path)
	}
	for id, key := range keys {
		if id == "" || key == "" {
			return nil, fmt.Errorf("密钥文件 %s 中的渠道 ID 或密钥为空（没有改动它，请修好或挪走）", path)
		}
	}
	return keys, nil
}

// SetKey 设置渠道 id 的密钥；key 为空表示删掉这把密钥。密钥文件坏了或权限太宽时不写，报错。
// 不检查 id 是不是现有渠道：删渠道时由调用方顺手 SetKey(id, "")。
func (s *Store) SetKey(id, key string) error {
	if id == "" {
		return errors.New("渠道 ID 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.keys()
	if err != nil {
		return err
	}
	if key == "" {
		if _, ok := keys[id]; !ok {
			return nil
		}
		delete(keys, id)
	} else {
		keys[id] = key
	}
	b, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(s.keysPath(), append(b, '\n'))
}

// writeFile 原子地写入 path（权限 0600）：同目录临时文件 → 落盘 → 改名。
func writeFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp") // CreateTemp 建出来就是 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // 改名成功后这里什么也不删
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
