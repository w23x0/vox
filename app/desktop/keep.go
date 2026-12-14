package desktop

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 保留录音（Settings.KeepAudio，缺省关）：开着时，每段送去识别的录音都存成本机的一个 WAV 文件（只留最近一段，
// 新的覆盖旧的），可以换了模型、语种、密钥之后「重新识别上一段」，特别是识别失败之后。
//
// 隐私：录音是用户说的原话。所以缺省不留；只存在 Vox 自己的私有目录（<数据目录>/vox/kept-audio，权限 0700）里，
// 文件权限 0600，不上传到别处（重新识别时只发给当时选的识别服务）；关掉开关或点「清除」立刻删掉。
//
// 竞争：录音结束、写文件和关开关 / 清除可能同时发生。写文件和删文件在同一把锁下，写之前再查一次「开关还开着、
// 这段录音之后没有清除过、这段没有被取消」，所以关掉或清除之后，之前已经开始的录音不会再把文件写回来。
// 录音中途取消的段不保留；识别中取消的段在取消前已经保留了，留着它（可以用它重新识别）。
type keptAudio struct {
	dir   string
	mu    sync.Mutex
	gen   uint64 // 每次清除加一：清除之前开始的录音不再写进来
	recID uint64 // 当前录音在本次运行中的编号。只有这一段失败时才能提示「重新识别」
}

const keptFile = "last-recording.wav"

// KeptAudio 是保留着的那段录音（不含内容）。
type KeptAudio struct {
	At         time.Time `json:"at"`         // 保存时间
	DurationMs int64     `json:"durationMs"` // 录音时长
}

func (k *keptAudio) path() string { return filepath.Join(k.dir, keptFile) }

func (k *keptAudio) generation() uint64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gen
}

// save 在 ok() 为真、而且 gen 之后没有清除过时写入 wav。返回是否写了。
func (k *keptAudio) save(gen, recID uint64, wav []byte, ok func() bool) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gen != k.gen || !ok() {
		return false, nil
	}
	if err := os.MkdirAll(k.dir, 0o700); err != nil {
		return false, err
	}
	// 目录是 Vox 专用的；万一权限被放宽了（比如手动建过），收回成只有自己能进。
	if fi, err := os.Stat(k.dir); err != nil {
		return false, err
	} else if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(k.dir, 0o700); err != nil {
			return false, fmt.Errorf("保留录音的目录 %s 别人也能读，改不了权限：%w", k.dir, err)
		}
	}
	if err := writeFileAtomic(k.path(), wav); err != nil {
		return false, err
	}
	k.recID = recID
	return true, nil
}

func (k *keptAudio) matches(recID uint64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return recID != 0 && k.recID == recID
}

// clear 删掉保留的录音；之前开始、还没写的录音也不会再写进来。
func (k *keptAudio) clear() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gen++
	k.recID = 0
	err := os.Remove(k.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (k *keptAudio) load() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	b, err := os.ReadFile(k.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("没有保留的录音：打开「保留最近一段录音」之后说的话才能重新识别")
	}
	return b, err
}

// exists 报告现在有没有保留的录音。
func (k *keptAudio) exists() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, err := os.Stat(k.path())
	return err == nil
}

// info 报告现在有没有保留的录音。按 16 位单声道算时长（WAV 头里的采样率）。
func (k *keptAudio) info() *KeptAudio {
	k.mu.Lock()
	defer k.mu.Unlock()
	f, err := os.Open(k.path())
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	head := make([]byte, 44)
	ka := &KeptAudio{At: fi.ModTime()}
	if n, _ := f.Read(head); n == 44 {
		if rate := int64(head[24]) | int64(head[25])<<8 | int64(head[26])<<16 | int64(head[27])<<24; rate > 0 {
			ka.DurationMs = (fi.Size() - 44) / 2 * 1000 / rate
		}
	}
	return ka
}
