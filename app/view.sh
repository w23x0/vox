#!/usr/bin/env bash
# 打开字幕观看平台：构建回放页面，在 127.0.0.1 起本地服务，用浏览器打开它打印出的地址。
# 参数原样交给 voxview，比如 ./view.sh -dir ~/my-recordings -addr 127.0.0.1:9000
# 录制和打分都在本机：默认读 app/recordings/，打分存到 app/recordings/ratings/<轮次>.json。
set -euo pipefail
cd "$(dirname "$0")"
export PATH="$HOME/.local/go/bin:$PATH"

if [[ ! -d frontend/node_modules ]]; then (cd frontend && npm install --no-audit --no-fund); fi
(cd frontend && npm run --silent build:viewer >/dev/null)
exec go run ./cmd/voxview "$@"
