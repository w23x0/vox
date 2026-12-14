//go:build !linux

package desktop

import (
	"errors"

	"github.com/w23x0/Vox/app/audio"
)

type noRecorder struct{}

func newRecorder() Recorder { return noRecorder{} }

var errNoRecording = errors.New("这个系统上还没有实现录音")

func (noRecorder) Record(string, int, func([]byte)) (func() error, error) { return nil, errNoRecording }

func (noRecorder) Microphones() ([]audio.Device, error) { return nil, errNoRecording }

func (noRecorder) Close() {}
