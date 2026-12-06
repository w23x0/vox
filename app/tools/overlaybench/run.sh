#!/bin/bash
# 在无头 sway 里开真 App 和 layer-shell 悬浮窗，回放一份字幕录制，逐个预设截图、记 CPU 和帧率。
# 不碰用户桌面：sway 用私有 XDG_RUNTIME_DIR，App 用临时 HOME。不需要音频服务、密钥和模型。
#
# 需要：sway、grim、pidstat（sysstat）、python3 + Pillow（生成背景、拼图）、已构建的 vox-app（见 CLAUDE.md）。
# 用法：cd app && go build -tags gtk3,production -o /tmp/vox-app . && ./tools/overlaybench/run.sh /tmp/vox-app [预设...]
# 环境变量：REC（录制，默认 game-night）、DUR（每个预设跑几秒，默认 90）、OUT（输出目录）、
#           WEBKIT_DISABLE_COMPOSITING_MODE=1（不经 GL 合成，纯 CPU 绘制；没有显卡的机器上更接近真实开销）。
# 输出：$OUT/<预设>/t*.png（各时刻截图，半分辨率）、pidstat.txt（每秒各进程 CPU）、app.log（含 -overlay-stats 帧统计）、
#       $OUT/summary.txt（每个预设：悬浮窗 WebKit 进程忙时平均 CPU、App 进程 CPU、帧率、慢帧比例、脚本耗时）。
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
app=$(realpath "$1"); shift
presets=("$@"); [ ${#presets[@]} -eq 0 ] && presets=(ticker rollup chat blocks study film columns confirm minimal)
rec=$(realpath "${REC:-$here/../../recordings/samples/game-night.jsonl}")
dur=${DUR:-90}
out=$(realpath -m "${OUT:-/tmp/overlaybench}")
work=$(mktemp -d)
mkdir -p "$out"
# 样式文件：默认外观 + 各预设的显示行为（由 Go 侧 captionstyle 生成，和 App 里选预设一样）。在换 HOME 之前跑，用本机的 Go 缓存
(cd "$here/../.." && go run ./tools/overlaybench/stylegen "$work/styles")
export XDG_RUNTIME_DIR=$work/run HOME=$work/home
mkdir -p -m 700 "$XDG_RUNTIME_DIR"; mkdir -p "$HOME"

python3 "$here/bench.py" background "$work/bg.png"
cat >"$work/sway.conf" <<CONF
output HEADLESS-1 resolution 1920x1080 bg $work/bg.png fill
default_border none
CONF
WLR_BACKENDS=headless WLR_RENDERER=pixman WLR_LIBINPUT_NO_DEVICES=1 sway -c "$work/sway.conf" >"$work/sway.log" 2>&1 &
sway_pid=$!
trap 'kill $sway_pid 2>/dev/null; rm -rf "$work"' EXIT
for i in $(seq 50); do [ -S "$XDG_RUNTIME_DIR/wayland-1" ] && break; sleep 0.1; done
export WAYLAND_DISPLAY=wayland-1 GDK_BACKEND=wayland SWAYSOCK=$(ls "$XDG_RUNTIME_DIR"/sway-ipc.*.sock)

for p in "${presets[@]}"; do
  d=$out/$p; rm -rf "$d"; mkdir -p "$d"
  start=$(date +%s.%N)
  "$app" -overlay-stats -overlay -caption-style "$work/styles/$p.json" -replay "$rec" >"$d/app.log" 2>&1 &
  pid=$!
  # 主窗口挪进 scratchpad（隐藏），桌面上只剩悬浮窗
  for i in $(seq 50); do swaymsg -q '[title="^Vox$"] move scratchpad' 2>/dev/null && break; sleep 0.2; done
  pidstat -h -u -p ALL 1 "$dur" >"$d/pidstat.txt" 2>&1 &
  ps_pid=$!
  for t in 8 15 25 40 55 70 85; do # 录制里的时刻；回放从 App 启动后约 2 秒开始
    [ "$t" -ge "$dur" ] && break
    w=$(echo "$t + 2 - ($(date +%s.%N) - $start)" | bc)
    [ "${w:0:1}" != "-" ] && sleep "$w"
    grim -s 0.5 "$d/t$t.png"
  done
  wait $ps_pid
  echo "$pid" >"$d/pid"
  kill $pid 2>/dev/null; wait $pid 2>/dev/null || true
done
python3 "$here/bench.py" summary "$out" "${presets[@]}" | tee "$out/summary.txt"
python3 "$here/bench.py" sheet "$out" "${presets[@]}"
