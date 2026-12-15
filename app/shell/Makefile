# Vox 桌面客户端（Linux）：共用前端 + 两套外壳。依赖：Go、Node 22+ / npm、gcc、pkg-config、
# GTK3 与 WebKitGTK 4.1 开发包（Debian/Ubuntu：libgtk-3-dev libwebkit2gtk-4.1-dev，悬浮层另用 xxd 和可选的 libgtk-layer-shell-dev）。
# 隔离测试另需 bwrap、dbus-run-session、sway、swaymsg、wtype、wl-clipboard、zenity，以及 PipeWire（pipewire、wireplumber、
# pipewire-pulse、pactl）——沙盒里起一套私有的，只有一个空设备，碰不到真实声卡和麦克风。产物都在 bin/、frontend/dist/、node_modules/，不入库。
.PHONY: all plugins frontend wails electron check test-sandbox run-wails run-electron clean

all: wails electron

# 悬浮层和普通窗口分别构建。未安装 gtk-layer-shell 时仍可使用 X11。
# Electron 不依赖 GTK 启动。缺少原生构建工具时仍能使用主界面和独立页面。
ifneq ($(shell command -v xxd >/dev/null && pkg-config --exists gtk+-3.0 webkit2gtk-4.1 gio-unix-2.0 && echo yes),)
layer_target = bin/vox-layer
else
$(info 缺少 xxd、GTK3 或 WebKitGTK，跳过原生悬浮层)
endif
layer_flags = $(shell pkg-config --exists gtk-layer-shell-0 && pkg-config --cflags --libs gtk-layer-shell-0 && echo -DHAVE_LAYER_SHELL)
bin/vox-layer: layer/main.c frontend/frame.html
	mkdir -p bin
	xxd -i -n frame_html frontend/frame.html bin/frame.h
	$(CC) -std=c11 -O2 -Wall -Ibin -o $@ layer/main.c $$(pkg-config --cflags --libs gtk+-3.0 webkit2gtk-4.1 gio-unix-2.0) $(layer_flags)

# 只准备可选的本地安装包，首次启动不加载、不连接。
plugins:
	mkdir -p bin/plugins/notebook bin/plugins/osc bin/plugins/link bin/plugins/subtitles
	cp ../plugins/notebook/plugin.json ../plugins/notebook/notebook.py ../plugins/notebook/book.html ../plugins/notebook/book.css ../plugins/notebook/book.js bin/plugins/notebook/
	cp ../plugins/osc/plugin.json ../plugins/osc/chat.py bin/plugins/osc/
	cp ../plugins/link/plugin.json ../plugins/link/link.html ../plugins/link/link.css ../plugins/link/link.js bin/plugins/link/
	cp ../plugins/subtitles/plugin.json ../plugins/subtitles/display.html ../plugins/subtitles/display.css ../plugins/subtitles/display.js bin/plugins/subtitles/
	cd .. && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o shell/bin/plugins/link/voxlink ./plugins/link

node_modules: package.json package-lock.json
	npm ci --no-audit --no-fund
	@touch node_modules

frontend: node_modules
	npm run -s build:frontend

# Wails 外壳：一个可执行文件，前端嵌在里面。
wails: frontend plugins $(layer_target)
	go build -tags gtk3,production -trimpath -ldflags='-s -w' -o bin/vox-wails ./wails

# Electron 外壳：electron 跑 electron/main.cjs，它再起 Go 子进程 bin/voxdesktop。
electron: frontend plugins $(layer_target)
	node -e "require('electron')"
	cd .. && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o shell/bin/voxdesktop ./cmd/voxdesktop

bin/sni: test/sni/main.go
	CGO_ENABLED=0 go build -o bin/sni ./test/sni

bin/fake: test/fake/main.go ../internal/fakeportal/fakeportal.go
	CGO_ENABLED=0 go build -o bin/fake ./test/fake

check: frontend
	npm run -s typecheck
	go vet -tags gtk3,production ./...

# 在私有沙盒里真的启动两套外壳测一遍（见 test/sandbox.sh）；可以 make test-sandbox ONLY=wails 只测一个。
test-sandbox: all bin/sni bin/fake
	test/sandbox.sh $(ONLY)

run-wails: wails
	./bin/vox-wails

run-electron: electron
	npx electron .

clean:
	rm -rf bin frontend/dist
