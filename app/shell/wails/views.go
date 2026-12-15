package main

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/w23x0/Vox/app/desktop"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// 一个独立页面对应一次打开操作。核心撤销页面时销毁窗口，手动关闭只结束本次显示。
type viewWindows struct {
	mu       sync.Mutex
	revision uint64
	windows  map[uint64]*application.WebviewWindow
}

func (d *viewWindows) sync(app *application.App, core *desktop.Core, state desktop.Workspace) {
	d.mu.Lock()
	if state.Revision <= d.revision {
		d.mu.Unlock()
		return
	}
	d.revision = state.Revision
	if d.windows == nil {
		d.windows = map[uint64]*application.WebviewWindow{}
	}
	keep := map[uint64]bool{}
	for _, p := range state.Plugins {
		for _, v := range p.Views {
			id := v.Window
			if id == 0 {
				continue
			}
			keep[id] = true
			if d.windows[id] != nil {
				continue
			}
			for _, spec := range p.Manifest.Views {
				if spec.ID != v.View {
					continue
				}
				width, height := spec.Width, spec.Height
				if width == 0 {
					width = 560
				}
				if height == 0 {
					height = 400
				}
				w := app.Window.NewWithOptions(application.WebviewWindowOptions{
					Name: fmt.Sprintf("view-%d", id), Title: p.Manifest.Name + " · " + spec.Name,
					Width: max(300, width), Height: max(160, height), MinWidth: 260, MinHeight: 140,
					URL: fmt.Sprintf("/window.html?window=%d", id),
				})
				d.windows[id] = w
				w.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
					go func() {
						d.mu.Lock()
						current := d.windows[id] == w
						if current {
							delete(d.windows, id)
						}
						d.mu.Unlock()
						if current {
							params, _ := json.Marshal(struct {
								desktop.ViewRef
								Open   bool
								Window uint64
							}{v.ViewRef, false, id})
							_, _ = core.Call("viewWindow", params)
						}
					}()
				})
				break
			}
		}
	}
	var close []*application.WebviewWindow
	for id, w := range d.windows {
		if !keep[id] {
			delete(d.windows, id)
			close = append(close, w)
		}
	}
	d.mu.Unlock()
	for _, w := range close {
		w.Close()
	}
}
