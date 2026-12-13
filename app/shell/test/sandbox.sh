#!/bin/bash
# 在私有沙盒里跑两套外壳的端到端测试（make test-sandbox 会先构建好再调它）。
#
# 隔离：bwrap 新建全部命名空间（进程、网络、IPC……），/home、/tmp、/run 都是空的 tmpfs，
# HOME / XDG_* 指到沙盒里的临时目录；会话总线由 dbus-run-session 新起一条；显示用无头 sway（不连真实显示器、
# 不开 Xwayland）；没有挂 PipeWire / PulseAudio 套接字，碰不到真实音频。托盘面板是 test/sni 假的那个。
# 仓库只读挂到 /lab，测试不会改到仓库，也碰不到用户真实的配置、自启项和桌面会话。
set -euo pipefail
cd "$(dirname "$0")/.."
[ -x /usr/bin/wtype ] || { echo "隔离测试需要 wtype 虚拟键盘" >&2; exit 1; }
for f in bin/vox-wails bin/voxdesktop bin/sni frontend/dist/index.html node_modules/electron/dist/electron; do
  [ -e "$f" ] || { echo "缺少 $f，先运行 make" >&2; exit 1; }
done
exec env -i PATH=/usr/bin:/bin HOME=/tmp/home USER=vox LANG=C.UTF-8 \
  XDG_RUNTIME_DIR=/tmp/runtime XDG_CONFIG_HOME=/tmp/home/.config XDG_CACHE_HOME=/tmp/home/.cache XDG_DATA_HOME=/tmp/home/.local/share \
  XDG_SESSION_TYPE=wayland XDG_CURRENT_DESKTOP=sway \
  WLR_BACKENDS=headless WLR_RENDERER=pixman WLR_LIBINPUT_NO_DEVICES=1 GDK_BACKEND=wayland NO_AT_BRIDGE=1 \
  WEBKIT_DISABLE_COMPOSITING_MODE=1 GST_REGISTRY=/tmp/gstreg ELECTRON_OZONE_PLATFORM_HINT=wayland \
  bwrap --unshare-all --die-with-parent --new-session \
    --ro-bind /usr /usr --symlink usr/bin /bin --symlink usr/lib /lib --symlink usr/lib64 /lib64 --ro-bind /etc /etc \
    --proc /proc --dev /dev --tmpfs /tmp --tmpfs /run --tmpfs /home \
    --ro-bind "$PWD" /lab --chdir /lab \
    /bin/bash -c 'mkdir -m700 -p /tmp/home /tmp/runtime && exec dbus-run-session --config-file=/lab/test/session-bus.conf -- /usr/bin/node /lab/test/e2e.mjs "$@"' e2e "$@"
