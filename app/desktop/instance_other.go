//go:build !unix

package desktop

import (
	"encoding/json"
	"errors"
)

// 单实例目前只做了 Linux（以及其他 unix）。Windows 上要换成命名管道 / 互斥量，做外壳时再补。

var (
	ErrRunning    = errors.New("desktop: Vox 已经在运行")
	ErrNotRunning = errors.New("desktop: Vox 没有在运行")
)

type Instance struct{ Watching func(open bool) }

func RuntimeDir() string { return "" }

func Claim(string) (*Instance, error) {
	return nil, errors.New("desktop: 这个系统还没做单实例")
}

func (*Instance) Serve(func(string, json.RawMessage) (any, error)) {}

func (*Instance) Emit(string, any) {}

func Request(string, string, any, any) error { return ErrNotRunning }

func (*Instance) Close() error { return nil }
