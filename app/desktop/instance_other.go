//go:build !unix

package desktop

import "errors"

// 单实例目前只做了 Linux（以及其他 unix）。Windows 上要换成命名管道 / 互斥量，做外壳时再补。

var ErrRunning = errors.New("desktop: Vox 已经在运行")

type Instance struct{}

func RuntimeDir() string { return "" }

func Claim(string) (*Instance, error) { return nil, errors.New("desktop: 这个系统还没做单实例") }

func (*Instance) Activations() <-chan struct{} { return nil }

func (*Instance) Close() error { return nil }
