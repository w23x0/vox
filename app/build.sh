#!/bin/sh
# 把 voxd 和仓库里的插件从当前源码重新编到 app/bin/。
# app/bin/ 不进 Git，改完插件不重编就会一直装到旧版本，所以每次都整目录重建。
set -eu
cd "$(dirname "$0")"
rm -rf bin/plugins
go build -o bin/voxd ./cmd/voxd
# 屏幕字幕的窗口。需要 libgtk-3-dev libwebkit2gtk-4.1-dev libgtk-layer-shell-dev，没装就跳过，其他功能照常。
rm -f bin/vox-screen
libs="gtk+-3.0 webkit2gtk-4.1 gio-unix-2.0 gtk-layer-shell-0"
if [ "$(uname)" = Linux ] && pkg-config --exists $libs 2>/dev/null; then
  ${CC:-cc} -std=c11 -O2 -Wall -Wno-deprecated-declarations -o bin/vox-screen screen/window/linux.c $(pkg-config --cflags --libs $libs)
else
  echo "没有编译 vox-screen，屏幕字幕用不了：缺少 $libs 的开发包" >&2
fi
for dir in plugins/*/; do
  name=$(basename "$dir")
  out=bin/plugins/$name
  mkdir -p "$out"
  if ls "$dir"*.go >/dev/null 2>&1; then
    entry=$(sed -n 's/.*"entry": *"\([^"]*\)".*/\1/p' "${dir}plugin.json")
    go build -o "$out/$entry" "./plugins/$name"
  fi
  find "$dir" -maxdepth 1 -type f ! -name '*.go' ! -name '*.md' -exec cp -p {} "$out/" \;
done
