//go:build !linux

package shortcuts

import "context"

// 其他平台还没做全局热键（Windows 以后用 RegisterHotKey 另做）。
type Options struct {
	AppID     string
	OnEvent   func(Event)
	OnChanged func([]Shortcut)
	OnReset   func()
}

type Portal struct{}

func Open(Options) (*Portal, error) { return nil, ErrUnsupported }

func (*Portal) Registered() error  { return ErrUnsupported }
func (*Portal) Version() uint32    { return 0 }
func (*Portal) CanConfigure() bool { return false }
func (*Portal) Close()             {}
func (*Portal) Reset()             {}
func (*Portal) Bind(context.Context, []Shortcut, string) ([]Shortcut, error) {
	return nil, ErrUnsupported
}
func (*Portal) List(context.Context) ([]Shortcut, error) { return nil, ErrUnsupported }
func (*Portal) Configure(context.Context, string, string) error {
	return ErrUnsupported
}
