package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// 密钥存在渠道文件旁边的 app-keys.json 里（权限 600，只有本人能读写），按渠道 ID 一把：{"<渠道 ID>": "<密钥>"}。
// 不放进渠道文件本身，是因为渠道会整个交给界面显示，密钥不能跟着出去。
//
// 早期版本存在系统钥匙串里（条目 "<渠道 ID>-api-key"）。还没有 app-keys.json 时从钥匙串搬一次：
// 读到的写进文件，写成功后删掉钥匙串里的那条；之后不再碰钥匙串。没搬到任何东西也写一个空文件，免得每次启动都去问钥匙串
// （KWallet 这类会弹解锁框）。
const keysFile = "app-keys.json"

const keyringService = "vox"

func keyringUser(channelID string) string { return channelID + "-api-key" }

// keysPathFor 是渠道文件旁边的密钥文件。
func keysPathFor(chPath string) string { return filepath.Join(filepath.Dir(chPath), keysFile) }

// readKeys 读密钥文件。文件不存在返回 (nil, false, nil)。
func readKeys(path string) (map[string]string, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	keys := map[string]string{}
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, false, fmt.Errorf("密钥文件 %s 格式不对：%w", path, err)
	}
	return keys, true, nil
}

// writeKeys 整体写密钥文件（先写临时文件再改名，权限 600）。
func writeKeys(path string, keys map[string]string) error {
	if keys == nil {
		keys = map[string]string{}
	}
	b, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // 临时文件原来就在、权限更宽时
		return err
	}
	return os.Rename(tmp, path)
}

// loadKeys 读出各渠道的密钥；还没有密钥文件时先从钥匙串搬过来（见文件头）。
func loadKeys(path string, channelIDs []string) (map[string]string, error) {
	keys, ok, err := readKeys(path)
	if err != nil || ok {
		return keys, err
	}
	keys = map[string]string{}
	for _, id := range channelIDs {
		if k, err := keyring.Get(keyringService, keyringUser(id)); err == nil && k != "" {
			keys[id] = k
		}
	}
	if err := writeKeys(path, keys); err != nil {
		return keys, fmt.Errorf("写入密钥文件失败：%w", err)
	}
	for id := range keys {
		if err := keyring.Delete(keyringService, keyringUser(id)); err != nil {
			log.Printf("密钥：已搬到 %s，但没能从钥匙串删掉 %s：%v", path, keyringUser(id), err)
		}
	}
	if len(keys) > 0 {
		log.Printf("密钥：已从系统钥匙串搬到 %s（%d 个渠道）", path, len(keys))
	}
	return keys, nil
}
