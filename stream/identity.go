package stream

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SeedSize 是机器主种子的字节数。
const SeedSize = 32

// 派生子密钥用的标签。主种子只用来派生，从不直接当密钥用，
// 这样签名密钥和收密钥用的 KEM 密钥互不相关，换掉其中一种算法也不影响另一种。
const (
	labelSign = "vox identity sign v1"
	labelKEM  = "vox identity kem v1"
)

// Identity 是一台机器的身份（ROADMAP「账号与机器身份」的机器那一半，提前在这里做，
// 因为签凭证要用它）。
//
// 只存一个 32 字节主种子，派生出 Ed25519 签名密钥和 X-Wing 收密钥用的密钥（wrap.go）。
// 私钥的存放由调用方决定：App 放系统钥匙串（Seed / IdentityFromSeed），内核和服务器放文件（LoadOrCreateIdentity）。
type Identity struct {
	seed [SeedSize]byte
	sign ed25519.PrivateKey
}

// NewIdentity 生成一个新的随机身份。
func NewIdentity() (*Identity, error) {
	var seed [SeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, err
	}
	return IdentityFromSeed(seed[:])
}

// IdentityFromSeed 从主种子恢复身份。
func IdentityFromSeed(seed []byte) (*Identity, error) {
	if len(seed) != SeedSize {
		return nil, fmt.Errorf("stream: 主种子应为 %d 字节，实际 %d", SeedSize, len(seed))
	}
	id := &Identity{}
	copy(id.seed[:], seed)
	sk, err := id.derive(labelSign, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	id.sign = ed25519.NewKeyFromSeed(sk)
	return id, nil
}

func (id *Identity) derive(label string, n int) ([]byte, error) {
	return hkdf.Key(sha256.New, id.seed[:], nil, label, n)
}

// Seed 返回主种子的副本，用于存进钥匙串。拿到它就等于拿到这台机器的身份。
func (id *Identity) Seed() []byte { return bytes.Clone(id.seed[:]) }

// PublicKey 返回签名公钥，也就是这台机器的身份公钥。
func (id *Identity) PublicKey() ed25519.PublicKey {
	return id.sign.Public().(ed25519.PublicKey)
}

// ID 返回机器身份的文本形式（base64url 公钥），给人看、写日志用。
func (id *Identity) ID() string { return EncodeID(id.PublicKey()) }

// EncodeID 把一台机器的身份公钥写成文本（和 Identity.ID 一样）。
func EncodeID(pub ed25519.PublicKey) string { return b64.EncodeToString(pub) }

// ParseID 是 EncodeID 的逆操作。
func ParseID(s string) (ed25519.PublicKey, error) {
	b, err := b64.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("stream: 机器身份无效：%q", s)
	}
	return ed25519.PublicKey(b), nil
}

// signCtx 用于域分离：同一把密钥签的凭证、持有者证明、密钥信封，彼此不能被挪用。
func signCtx(ctx string, parts ...[]byte) []byte {
	n := len(ctx) + 1
	for _, p := range parts {
		n += len(p)
	}
	m := make([]byte, 0, n)
	m = append(m, ctx...)
	m = append(m, 0)
	for _, p := range parts {
		m = append(m, p...)
	}
	return m
}

func (id *Identity) signMsg(ctx string, parts ...[]byte) []byte {
	return ed25519.Sign(id.sign, signCtx(ctx, parts...))
}

func verifyMsg(pub ed25519.PublicKey, sig []byte, ctx string, parts ...[]byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, signCtx(ctx, parts...), sig)
}

// 身份文件格式：一行 "vox-identity-v1 <base64 主种子>"。用文本是为了出问题时人能看懂是什么文件。
const identityFileTag = "vox-identity-v1"

// DefaultIdentityPath 是内核默认的身份文件位置（和本机令牌放在一起）。
func DefaultIdentityPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "identity"), nil
}

// LoadOrCreateIdentity 读取身份文件，不存在就生成一个（权限 0600，目录 0700）。
//
// 文件对组或其他人可读时拒绝加载，而不是悄悄改权限：那说明私钥可能已经泄露，该让人知道。
func LoadOrCreateIdentity(path string) (*Identity, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return createIdentityFile(path)
	}
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("stream: 身份文件 %s 权限是 %o，别人也能读，请改成 600", path, fi.Mode().Perm())
	}
	tag, enc, ok := strings.Cut(strings.TrimSpace(string(b)), " ")
	if !ok || tag != identityFileTag {
		return nil, fmt.Errorf("stream: %s 不是 Vox 身份文件", path)
	}
	seed, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, fmt.Errorf("stream: 身份文件 %s 内容损坏", path)
	}
	return IdentityFromSeed(seed)
}

func createIdentityFile(path string) (*Identity, error) {
	id, err := NewIdentity()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	line := identityFileTag + " " + base64.StdEncoding.EncodeToString(id.seed[:]) + "\n"
	// 先写临时文件再硬链接到目标：链接是原子的，目标已存在时失败。两个进程同时首次启动，
	// 只有一个能链接成功，另一个读到的一定是写完整的文件，不会读到半截。
	tmp, err := os.CreateTemp(filepath.Dir(path), ".identity-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.WriteString(line); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); errors.Is(err, os.ErrExist) {
		return LoadOrCreateIdentity(path)
	} else if err != nil {
		return nil, err
	}
	return id, nil
}
