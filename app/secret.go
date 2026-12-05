package main

import (
	"errors"
	"os"

	"github.com/zalando/go-keyring"
)

// 密钥存在系统钥匙串里（Linux 上是 Secret Service：KWallet / GNOME Keyring 都实现了它），
// go-keyring 通过 D-Bus 访问，纯 Go，不需要 libsecret。
const (
	keyringService = "vox"
	keyringUser    = "dashscope-api-key"
)

// 密钥来源，展示给界面（只说来源，不回传密钥本身）。
const (
	keyFromKeyring = "keyring"
	keyFromEnv     = "env"
)

// loadKey 先查钥匙串，再退回环境变量 DASHSCOPE_API_KEY（开发期从 .env 导入）。
func loadKey() (key, source string) {
	if k, err := keyring.Get(keyringService, keyringUser); err == nil && k != "" {
		return k, keyFromKeyring
	}
	if k := os.Getenv("DASHSCOPE_API_KEY"); k != "" {
		return k, keyFromEnv
	}
	return "", ""
}

func saveKey(key string) error {
	if key == "" {
		return errors.New("密钥为空")
	}
	return keyring.Set(keyringService, keyringUser, key)
}
