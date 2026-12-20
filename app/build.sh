#!/bin/sh
# 把 voxd 和仓库里的插件从当前源码重新编到 app/bin/。
# app/bin/ 不进 Git，改完插件不重编就会一直装到旧版本，所以每次都整目录重建。
set -eu
cd "$(dirname "$0")"
rm -rf bin/plugins
go build -o bin/voxd ./cmd/voxd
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
