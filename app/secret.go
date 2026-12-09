package main

import (
	"errors"

	"github.com/zalando/go-keyring"
)

// 密钥存在系统钥匙串里（Linux 上是 Secret Service：KWallet / GNOME Keyring 都实现了它），
// go-keyring 通过 D-Bus 访问，纯 Go，不需要 libsecret。每个渠道一把，条目名 "<渠道 ID>-api-key"
// （内置渠道的 ID 就是厂商名，和早期版本按厂商存的条目同名，老用户存过的密钥直接可用）。
const keyringService = "vox"

func keyringUser(channelID string) string { return channelID + "-api-key" }

// loadKey 读钥匙串里某个渠道的密钥，没有返回空。
// 没填密钥时不在这里退回读环境变量：driver 自己按规则退回（只对官方地址），界面上的来源说明见 keySource。
func loadKey(channelID string) string {
	k, err := keyring.Get(keyringService, keyringUser(channelID))
	if err != nil {
		return ""
	}
	return k
}

func saveKey(channelID, key string) error {
	if key == "" {
		return errors.New("密钥为空")
	}
	return keyring.Set(keyringService, keyringUser(channelID), key)
}

// deleteKey 删掉钥匙串里的密钥。本来就没有不算错。
func deleteKey(channelID string) error {
	if err := keyring.Delete(keyringService, keyringUser(channelID)); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}
