#!/usr/bin/env bash
# 启动桌面 App。
# 从 IDE 内置终端、ssh 等地方启动时，环境里常常没有图形会话变量（WAYLAND_DISPLAY / DISPLAY），
# GTK 会报 "cannot open display"。这里缺什么就从 systemd 用户会话里补上——KDE/GNOME 登录时都会把它们写进去。
set -euo pipefail
cd "$(dirname "$0")"

if [[ -z "${WAYLAND_DISPLAY:-}" && -z "${DISPLAY:-}" ]]; then
  while IFS='=' read -r k v; do
    case "$k" in
      WAYLAND_DISPLAY|DISPLAY|XDG_SESSION_TYPE|XDG_CURRENT_DESKTOP) export "$k=$v" ;;
    esac
  done < <(systemctl --user show-environment)
fi

# 开发期从仓库根 .env 读 API Key（界面里填过、存进钥匙串的话可以不要）。
if [[ -f ../.env ]]; then set -a; . ../.env; set +a; fi

exec ./bin/vox-app "$@"
