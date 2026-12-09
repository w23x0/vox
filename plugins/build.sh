#!/usr/bin/env bash
# 编译随 App 附带的插件：plugins/build.sh <App 所在目录>
# 每个插件装成 <目录>/plugins/<id>/（可执行文件 + plugin.json），App 启动时在自己旁边的 plugins/ 里找它们。
set -euo pipefail
out="${1:?用法：plugins/build.sh <App 所在目录>}"
cd "$(dirname "$0")/.."
mkdir -p "$out"
out="$(cd "$out" && pwd)"
for dir in plugins/*/; do
  id="$(basename "$dir")"
  [[ -f "$dir/plugin.json" ]] || continue
  exe="$(sed -n 's/^ *"exec": *"\([^"]*\)".*/\1/p' "$dir/plugin.json")"
  dst="$out/plugins/$id"
  rm -rf "$dst" && mkdir -p "$dst"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$dst/$exe" "./$dir"
  cp "$dir/plugin.json" "$dst/"
  echo "插件 $id → $dst"
done
