# Vox 桌面客户端（Linux）：共用前端 + 两套外壳。依赖：Go、Node 22+ / npm、gcc、pkg-config、
# GTK3 与 WebKitGTK 4.1 开发包（Debian/Ubuntu：libgtk-3-dev libwebkit2gtk-4.1-dev，只有 Wails 外壳要）。
# 隔离测试另需 bwrap、dbus-run-session、sway、swaymsg、wtype、wl-clipboard、zenity，以及 PipeWire（pipewire、wireplumber、
# pipewire-pulse、pactl）——沙盒里起一套私有的，只有一个空设备，碰不到真实声卡和麦克风。产物都在 bin/、frontend/dist/、node_modules/，不入库。
.PHONY: all plugins frontend wails electron check test-sandbox run-wails run-electron clean

all: wails electron

# 只准备可选的本地安装包，首次启动不加载、不连接。
plugins:
	mkdir -p bin/plugins/notebook bin/plugins/osc bin/plugins/link
	cp ../plugins/notebook/plugin.json ../plugins/notebook/notebook.py bin/plugins/notebook/
	cp ../plugins/osc/plugin.json ../plugins/osc/chat.py bin/plugins/osc/
	cp ../plugins/link/plugin.json bin/plugins/link/
	cd .. && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o shell/bin/plugins/link/voxlink ./plugins/link

node_modules: package.json package-lock.json
	npm ci --no-audit --no-fund
	@touch node_modules

frontend: node_modules
	npm run -s build:frontend

# Wails 外壳：一个可执行文件，前端嵌在里面。
wails: frontend plugins
	go build -tags gtk3,production -trimpath -ldflags='-s -w' -o bin/vox-wails ./wails

# Electron 外壳：electron 跑 electron/main.cjs，它再起 Go 子进程 bin/voxdesktop。
electron: frontend plugins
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
