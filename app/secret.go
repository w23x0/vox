package main

import (
	"errors"
	"os"

	"github.com/zalando/go-keyring"

	"github.com/w23x0/Vox/app/pipeline"
)

// 密钥存在系统钥匙串里（Linux 上是 Secret Service：KWallet / GNOME Keyring 都实现了它），
// go-keyring 通过 D-Bus 访问，纯 Go，不需要 libsecret。每家厂商一把，条目名 "<厂商 ID>-api-key"
// （阿里云的条目名和早期版本的 "dashscope-api-key" 相同，老用户存过的密钥直接可用）。
const keyringService = "vox"

func keyringUser(v pipeline.Vendor) string { return v.ID + "-api-key" }

// 密钥来源，展示给界面（只说来源，不回传密钥本身）。
const (
	keyFromKeyring = "keyring"
	keyFromEnv     = "env"
)

// loadKey 先查钥匙串，再退回厂商声明的环境变量（开发期从 .env 导入）。
func loadKey(v pipeline.Vendor) (key, source string) {
	if k, err := keyring.Get(keyringService, keyringUser(v)); err == nil && k != "" {
		return k, keyFromKeyring
	}
	if v.KeyEnv != "" {
		if k := os.Getenv(v.KeyEnv); k != "" {
			return k, keyFromEnv
		}
	}
	return "", ""
}

func saveKey(v pipeline.Vendor, key string) error {
	if key == "" {
		return errors.New("密钥为空")
	}
	return keyring.Set(keyringService, keyringUser(v), key)
}

// deleteKey 删掉钥匙串里的密钥。本来就没有不算错。
func deleteKey(v pipeline.Vendor) error {
	if err := keyring.Delete(keyringService, keyringUser(v)); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}
