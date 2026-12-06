#!/bin/bash
# 在隔离沙盒里用真 KDE portal 跑 TestKDESandbox（见 sandbox_linux_test.go）。不碰用户桌面：
#   bwrap：tmpfs 盖住 $HOME、$XDG_RUNTIME_DIR、/tmp/.X11-unix（看不到用户的 session bus / Wayland / PipeWire）；
#   dbus-run-session：私有 session bus；kwin_wayland --virtual：无头 KWin（kglobalaccel 在它进程里）；
#   xdg-desktop-portal / -kde 由私有 bus 按需激活。
# 需要：bwrap、dbus-run-session、kwin_wayland、xdg-desktop-portal-kde。用法：cd app && ./shortcuts/sandbox_kde.sh
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -c -o "$work/shortcuts.test" ./shortcuts

cat >"$work/inner.sh" <<'IN'
#!/bin/bash
set -e
unset DISPLAY
export XDG_CURRENT_DESKTOP=KDE XDG_SESSION_TYPE=wayland QT_QPA_PLATFORM=wayland KDE_FULL_SESSION=true KDE_SESSION_VERSION=6
# 先交给 dbus 的按需激活环境：KWin 一起来就会拉起 portal，portal 靠 XDG_CURRENT_DESKTOP 选 KDE 后端。
dbus-update-activation-environment WAYLAND_DISPLAY=wayland-vox XDG_CURRENT_DESKTOP XDG_SESSION_TYPE QT_QPA_PLATFORM KDE_FULL_SESSION KDE_SESSION_VERSION XDG_RUNTIME_DIR HOME
kwin_wayland --virtual --no-lockscreen --socket wayland-vox >"$WORK/kwin.log" 2>&1 &
for i in $(seq 100); do [ -S "$XDG_RUNTIME_DIR/wayland-vox" ] && break; sleep 0.1; done
export WAYLAND_DISPLAY=wayland-vox VOX_PORTAL_SANDBOX=kde
sleep 1
"$WORK/shortcuts.test" -test.run TestKDESandbox -test.v
IN
chmod +x "$work/inner.sh"

uid=$(id -u)
env -i PATH=/usr/bin:/bin HOME="$HOME" USER="$USER" LANG=C.UTF-8 XDG_RUNTIME_DIR=/run/user/$uid WORK="$work" \
  bwrap --dev-bind / / --tmpfs /run/user/$uid --tmpfs "$HOME" --tmpfs /tmp/.X11-unix --bind "$work" "$work" \
  --unshare-pid --die-with-parent \
  dbus-run-session -- "$work/inner.sh" 2>&1 | grep -E '^(=== |--- |    |PASS|FAIL|ok)' || true
