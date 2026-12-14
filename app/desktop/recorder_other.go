//go:build !linux

package desktop

import "errors"

type noRecorder struct{}

func newRecorder() Recorder { return noRecorder{} }

func (noRecorder) Record(int, func([]byte)) (func() error, error) {
	return nil, errors.New("这个系统上还没有实现录音")
}

func (noRecorder) Close() {}
