# vox-headless —— 无屏档（小主板 ARM64 Linux）入口

跟 `app/src-tauri`（桌面档）**并列的第二个外壳**，不是它的分支：同一份芯（`vox-core`）、自己的
音频后端（`vox-audio-alsa`，**ALSA 直开**——桌面档才是 PipeWire），差别只有"入口"与"起了哪些东西"。
**不依赖 Tauri**，所以盒子上不需要 GTK / WebKitGTK（验收项：`cargo tree -p vox-headless | grep -c tauri` = 0）。

**为什么无屏档是 ALSA 而不是桌面档那一份 PipeWire**（`DIRECTIONS.md` §8 第 17 行，2026-09-26 裁决；
`docs/plans/S4-C-ALSA.md` §6.2）：按档位定、不做运行时探测切换——`host_ceiling(linux_headless)` 里没有
`program_tap` / `virtual_mic`，所以"PipeWire 在不在"在这一档一位能力位都不影响；ALSA 直开还少一层
服务层（`pipewire-alsa` 的桥会把 `default` 导过去，等于双重路由）。

起因与逐条依据在 `docs/platform/EMBEDDED.md`（本文件只讲**怎么用**）。

## 1. 跑起来

```bash
vox-headless [--config <settings.json>]
                   [--print-capabilities | --print-composition | --dry-run]
                   [--start <speak|listen|all>] [--run-for <秒>]
```

| 开关 | 做什么 |
| --- | --- |
| `--config <path>` | `settings.json` 的**文件**路径。不给就按三级回落取：`$VOX_CONFIG_DIR` → `$XDG_CONFIG_HOME/vox` → `$HOME/.config/vox` |
| `--print-capabilities` | 装配后打一份 `CapabilityReport` JSON（stdout）就退。**只读**：不碰音频设备（不枚举设备目录、不探 ALSA 可用性）、不建配置目录、不写文件、不监听端口 |
| `--print-composition` | 装配后打一份**两条腿的清单 + 有效能力位**的 JSON（stdout）就退（见 §3）。**只读**，同上 |
| `--dry-run` | 只装配：验两条腿的清单装不装得上、打能力报告，**不碰音频设备（不枚举设备目录、不探 ALSA 可用性）、不建配置目录、不写文件、不监听端口、不开流、不起流水线**，退出 |
| `--start <speak\|listen\|all>` | 一直跑的模式下，起来就开哪几条腿。不给 = 什么都不开（只当控制面宿主） |
| `--run-for <秒>` | 跑够这么多秒自己收摊（冒烟/自检用）；`0` 或不给 = 一直跑 |

退出码：`0` 成功 ｜ `2` 运行期失败 ｜ `3` 用法错误。

**配置目录里那四个文件**（与桌面档同名同义）：`settings.json` / `usage.json` / `secret.json`
（0600，无屏盒子上常常没有 Secret Service，这一份就是兜底）/ `control.json`（控制面握手文件）。
API 密钥也可以走环境变量覆盖：`VOX_API_KEY_ALIYUN` / `VOX_API_KEY_GEMINI`（优先于文件）。
日志级别走 `VOX_LOG`（tracing 的 EnvFilter 语法）。

**重采样档走环境变量 `VOX_RESAMPLE_QUALITY`**（**只有这一档读它**；桌面档与共享宿主层都不看）：

| 取值 | 效果 |
| --- | --- |
| 不设（**缺省**） | `cheap`：**升采样方向**用线性插值（`vox_dsp::ports::cheap_resample_factory`），降采样 / 同率仍落回 sinc |
| `cheap` | 同上 |
| `sinc` | 全走 sinc（`vox_dsp::ports::resample_factory`），与桌面档同一档音质 |
| 其它任何值 | **启动失败**（退出码 `2`），报错里说清只认 `"sinc"` / `"cheap"`——**不静默回落**（`.omp/RULES.md` #4） |

档位策略在 `platform::{RESAMPLE_QUALITY_ENV, resample_quality_from_env, resample_factory_for}`；
**上行那一半与播放端口内部那一半取同一个决定**（同一次读），启动日志里记一行实际档（`headless::host_ports`
的 `tracing::info!`，字段 `env` / `quality`）。依据见
[`docs/plans/S4-C-GATE-RESAMPLE.md`](../../docs/plans/S4-C-GATE-RESAMPLE.md) §3.4 / §3.5。

样例配置见 `settings.example.json`——它是**部分配置**：没写到的格子走出厂缺省（读设置走
`Settings::from_json` 的 migrate + normalize，坏配置也只会退回缺省，不会让服务起不来）。
**控制面（Agent 面）默认是关的**，要开得自己在 `settings.json` 里写：

```json
{ "control": { "enabled": true, "port": 0 } }
```

### 1.1 局域网控制面（可选，默认关）

无屏盒子上不能 ssh 进去点设置时，让局域网里的桌面 / Agent 直接连它（S4 稿 §2.4）：

```json
{ "control": { "enabled": true, "port": 0, "lan": true } }
```

- 服务绑 `0.0.0.0`，启动日志里打出一行**一次性配对码**（8 字符，5 分钟内有效）——
  `journalctl -u vox-headless` 就能看到，能读到这条日志的人就是坐在盒子前的人。
- 客户端拿码换长期 token（一次性）：`curl -X POST http://<盒子IP>:<端口>/pair \
  -H 'Content-Type: application/json' -d '{"code":"XXXXXXXX"}'` → `{"token":"…"}`。
  之后所有请求带 `Authorization: Bearer <token>`，协议面还是 `POST /mcp`。
- token 落在 `<config_dir>/control-token`（0600），**跨重启有效**——配过对的客户端不用重配。
  错码试满 5 次或超 5 分钟，码即作废：重启服务，journal 里出新码。
- 鉴权一层不少：没有 / 错 token 一律 401，授权位（`control.allow_*`）与总闸
  （`control.enabled`）照常生效——**局域网只是"听得多远"，不是"谁能用"**。
- 端口写进握手文件 `control.json`；本机 CLI 仍走 `127.0.0.1`，不受影响。

### 1.2 媒体面（S3：网络音频进出，默认关）

无屏档"听人说话"的输入可以是网络（`net_in`），"对外说话"的译音可以发给对端（`net_out`）：

```json
{ "net": { "enabled": true, "listen": "127.0.0.1:0" } }
```

- **入站**：监听真的绑上 = `net_in` 位为真。启动日志打实际地址；同机对端读
  `<配置目录>/media.json`（0600，含实际地址 + 本机 token；**停服即擦**）。
  跨机对端：把上面那份 token 抄进对端的密钥库（键 `net_audio.peer_token`）。
- **出站**：`net.peer` 配 `ws://` / `wss://` 地址，且**密钥库里先存对端凭据**
  （键 `net_audio.peer_token`——没有它出站不启，`net_out` 如实报 `not_wired`）。
  出站池起来了位就为真；**连接状态不进位**（对端重启不是"这台设备没能力"），
  连接好坏看统计（journal 的结构化日志）。
- 凭据三件：本机 token 住密钥库（键 `net_audio.token`，首次生成后跨重启不变）；
  `media.json` 只是发布面；**配置文件永不承载秘密**。密钥库存不下时照常起、
  用进程内临时 token，journal 里有警告。
- 浏览器对端走 `Sec-WebSocket-Protocol: vox.media.v1.<token>` 子协议通道；
  带 `Origin` 的握手必须逐字命中 `net.allowed_origins`（缺省空 = 全拒，fail-closed）。
- 协议与帧格式、抖动缓冲：[`docs/plans/S3-NET-AUDIO.md`](../../docs/plans/S3-NET-AUDIO.md)。

## 2. 装成服务（systemd）

两份 unit，**推荐用户单元**：

| 文件 | 装到 | 形态 |
| --- | --- | --- |
| `systemd/user/vox-headless.service` | `~/.config/systemd/user/` | `systemd --user`，**推荐**（实时优先级那条路不被 cgroup 挡住） |
| `systemd/system/vox-headless.service` | `/etc/systemd/system/` | 系统服务，带 `User=`；有两条固有代价，装之前读它文件头 |

两份都有：`Type=exec`、`Restart=on-failure`（+ `RestartSec` / `RestartSteps` / `RestartMaxDelaySec`
指数退避，**要 systemd ≥ 254**，见 §2.4）、`StateDirectory=` / `RuntimeDirectory=`（都叫
`vox-headless`，**故意不与配置目录 `vox` 同名**，理由见 §2.4）、`LimitRTPRIO=`、
`VOX_LOG=`。系统单元的依赖是 `After=network.target`（用户单元是 `After=default.target`，
两者不是一回事，别互抄）。

### 2.1 用户单元（推荐）

```bash
install -Dm755  bin/vox-headless                      ~/.local/bin/vox-headless
install -Dm644  systemd/user/vox-headless.service     ~/.config/systemd/user/vox-headless.service
mkdir -p ~/.config/vox && install -Dm644 settings.example.json ~/.config/vox/settings.json
$EDITOR ~/.config/vox/settings.json   # 按需改：目标语言、要抓的程序（密钥见 §2.3）
systemctl --user daemon-reload
systemctl --user enable --now vox-headless
loginctl enable-linger "$USER"          # 没人登录也活着（只做一次）
journalctl --user -u vox-headless -f
```

### 2.2 系统单元（备用）

```bash
sudo useradd --system --home /var/lib/vox --shell /usr/sbin/nologin vox
sudo install -Dm755 bin/vox-headless                  /usr/local/bin/vox-headless
sudo install -Dm644 systemd/system/vox-headless.service /etc/systemd/system/vox-headless.service
# 配置目录（= `--config` 指的那一份）自己建、归给服务用户：systemd 的 `StateDirectory=` 是
# 另一个名字（`/var/lib/vox-headless`，见 §2.4；那个落点**本机没真跑**，部署机装完核一次），
# 所以这个目录**不会**被它建出来，而服务要往里写 usage.json / secret.json / control.json。
sudo install -d -m755 -o vox -g vox /var/lib/vox
sudo install -Dm644 -o vox -g vox settings.example.json /var/lib/vox/settings.json
sudo systemctl daemon-reload && sudo systemctl enable --now vox-headless
```

### 2.3 两条必须知道的

- **实时优先级**：音频读写线程要提优先级就得有 `RLIMIT_RTPRIO`。systemd 给每个 **system** 服务单独的
  cpu cgroup，其 `cpu.rt_runtime_us` 缺省是 **0** → 申请 RT 直接 `EPERM`
  （<https://systemd.io/MY_SERVICE_CANT_GET_REALTIME/>）。所以：**优先 `--user`**；非要用系统单元就得
  `LimitRTPRIO=` **加上**给 cgroup 放行预算（`systemctl set-property … CPUAccounting=yes` + drop-in 写
  `cpu.rt_runtime_us`，见那份 unit 的文件头）。拿不到 RT 不会让服务起不来，只是音频线程退化成普通调度。
- **音频服务**：ALSA **没有 daemon**，这条依赖链上没有任何音频服务可等（system 单元里**不要**写
  `After=pipewire.service`：那是桌面档的事，而且那个名字在 system 管理器里不存在）。设备访问是
  logind 的 uaccess ACL（`/dev/snd/*`），所以要 `--user` 或 `loginctl enable-linger`。本程序启动时
  自己探 ALSA（探不到只记一条提示），不影响它接控制面。
- **API 密钥怎么给**（两条路，环境变量优先）：
  ① 环境变量 `VOX_API_KEY_ALIYUN` / `VOX_API_KEY_GEMINI`。服务里用 drop-in 给——
     `systemctl --user edit vox-headless` 然后 `[Service]` 段写
     `Environment=VOX_API_KEY_ALIYUN=sk-…`。**别写进 unit 文件本身**（那份会进版本库/镜像）。
  ② 配置目录下的 `secret.json`（0600），格式就是一个对象：`{"aliyun":"sk-…"}`。
     密钥落盘时启动日志里会有一条明文警告（无屏盒子上常常没有 Secret Service，这一份是兜底）。

**没有 `Type=notify` / `WatchdogSec=`**：那两样要本程序在就绪时发 `READY=1`、活着时定期发
`WATCHDOG=1`——**这一版还没实现**（发了才算数），所以 unit 里不写，免得 systemd 等一个永远不来的
通知。目前"活没活着"看 `Type=exec` + `Restart=on-failure` + 日志。

### 2.4 版本下限与两个名字

- **`RestartSteps=` / `RestartMaxDelaySec=` 要 systemd ≥ 254**（本仓库的 unit 在 259 上验过）。
  更老的 systemd **不认这两个键**：它忽略它们、退回"每次恒定等 `RestartSec=3`"——重启照旧，
  只是不会指数退避（journal 里会各刷一条 "Unknown key" 警告）。老系统上要么升 systemd，
  要么把那两行删掉（删掉后行为就是"恒定 3 秒"）。
- **`StateDirectory=` / `RuntimeDirectory=` 取 `vox-headless`，不取 `vox`**：状态目录
  与配置目录**同名**时，systemd 认为这是"从 253 及更早版本升上来的老部署"，会把状态目录
  **软链**到配置目录上（`~/.local/state/vox -> ../../.config/vox`），并**在第一次启动
  时**——也就是软链建出来**之前**的那一次——记一条迁移消息，**之后不再记**。判据是"状态目录还
  不在、同名配置目录已在"：软链一建出来，这个条件就不成立了。本机 systemd 259 实测（探针 unit：
  同名 `~/.config/<名字>` 已建、`~/.local/state/<名字>` 未建）：连起 3 次，那条
  `Unit state directory … missing but matching configuration directory … exists, assuming update
  from systemd 253 or older, creating compatibility symlink` 只出 **1** 条；把软链删掉再起，才又出
  1 条。名字不同则根本不走这条兼容路径——直接建真目录、一条消息都不记。今天这两个目录里还没有
  任何文件（见 §5），留着是给"属于服务自己的运行期/状态文件"占位。**代价**：`StateDirectory=`
  不再顺带把配置目录建出来——系统单元的 `/var/lib/vox` 因此要在安装时自己建（见 §2.2），
  用户单元的 `~/.config/vox` 本来就在安装步骤里 `mkdir -p`。
- **`StateDirectory=` 的落点**看 `systemd.exec` 的表 2（"Automatic directory creation and
  environment variables"）：`StateDirectory=` 的 system 列是 `/var/lib/`、user 列是
  `$XDG_STATE_HOME`（缺省 `~/.local/state`）。所以系统单元这份落在
  `/var/lib/vox-headless`，用户单元那份落在 `~/.local/state/vox-headless`。
  **本机没有 root，系统单元这一条没真跑**（系统服务起不了，只能过 `systemd-analyze verify` 的
  静态检查）——落点是从 `man systemd.exec` 的规则读出来的，**部署机首次安装时用
  `ls -ld /var/lib/vox-headless` 核一次**。用户单元那一份本机实测过（用**同名**的探针 unit：
  `StateDirectory=vox-headless`，且 `~/.config/vox-headless` 不存在）：建出来的是真目录
  `~/.local/state/vox-headless`，journal 里一条迁移消息都没有。

## 3. 验收读法（机器读的那一面）

```bash
# 这台盒子能做什么（能力位报告）
vox-headless --config <settings.json> --print-capabilities | jq '.tier'          # => "linux_headless"

# 两条腿现在会怎么装（S0 §4.3-A 的验收出口）
vox-headless --config <settings.json> --print-composition | jq '.speak.ops[].kind'
#   => "mono" "denoise" "gate" "resample"
vox-headless --config <settings.json> --print-composition | jq '.capabilities.host.mic'
#   => { "enabled": true, "reason": null }
vox-headless --config <settings.json> --print-composition | jq '.listen.in'
#   => []（缺省：没配环回目标，媒体面也没开——配了 "net": {"enabled":true,"listen":…} 后
#      这里是 [{ "kind": "net_in", "pipe": "default", "block_ms": 20 }]）

# 逐条验清单装不装得上（只读：不碰音频设备、不连云端、不建目录、不写文件；unit 起来之前当自检用）
vox-headless --config <settings.json> --dry-run
```

**三条报告命令都是只读的**（`--print-capabilities` / `--print-composition` / `--dry-run`）：
清单与能力位只由**设置 + 宿主事实**决定（`Composition::of(设置, 事实)` / "档位上限 − 关掉的位"），
所以它们**连音频设备都不碰**（不枚举设备目录、也不探"ALSA 在不在"）、**不建配置目录**、
不写任何文件、不监听端口、不起流水线。

`--print-composition` 的 stdout **只有那一份 JSON**（日志走 stderr），键是：
`capabilities`（当前有效位）、`speak` / `listen`（这条腿现在派出来的清单，派不出来就是 `null`）、
`errors`（派不出来的理由，`code` 是 S1 的 `DomainErrorCode`）。清单本身与 S1 的
`describe_endpoint` 用**同一个函数**派生（`vox_mcp::endpoints::manifest`），所以打印出来的与 Agent
面看到的是同一份；这份 JSON 的**组装**也只有一个函数（`vox_mcp::endpoints::document`）。桌面档是
同一条命令（`app/src-tauri/src/composition.rs`），调的是同一个组装函数，形状逐字相同。

## 4. 打包

```bash
tools/package-headless.sh                                      # 本机（在板上原生编译）
tools/package-headless.sh --target aarch64-unknown-linux-gnu    # 交叉（要目标 sysroot + linker）
tools/package-headless.sh --profile debug                      # 冒烟用，快
```

产物：`tools/bundle/vox-headless-<版本>-<目标三元组>.tar.gz`（`--out` 可改；缺省那个目录
是仓库 `.gitignore` 里排除掉的，跟 `/tools/signing/` 同一类），里面是

```text
bin/vox-headless                     # 二进制
systemd/user/vox-headless.service    # §2.1
systemd/system/vox-headless.service  # §2.2
settings.example.json                      # 部分配置样例
README.md                                  # 本文件
```

tar 里刻意**不含**托盘图标之类桌面档的资源；归档参数（`--sort=name` / `--mtime=@0` /
`--owner=0`）、`SOURCE_DATE_EPOCH` 与二进制路径都固定，同一份源码 + 同一套工具链出同一个哈希。

### 4.1 deb（S4-D，`EMBEDDED.md` §3.8 第 8 条）

```bash
tools/package-headless.sh --format deb            # amd64 本机
tools/package-headless.sh --format deb --target aarch64-unknown-linux-gnu \
    --depends 'libc6 (>= 2.36), libasound2 (>= 1.2.6), libgcc-s1 (>= 12), adduser'   # 交叉
```

产物 `tools/bundle/vox-headless-<版本>_<架构>.deb`（架构名 = Debian 的：`amd64` / `arm64` /
`armhf`），装的布局：

| 路径 | 内容 |
| --- | --- |
| `/usr/local/bin/vox-headless` | 二进制（系统单元 `ExecStart` 就是它） |
| `/usr/lib/systemd/system/vox-headless.service` | 系统单元（§2.2） |
| `/usr/lib/systemd/user/vox-headless.service` | 用户单元（§2.1，推荐档仍是手动装） |
| `/usr/share/vox-headless/settings.example.json` | 部分配置样例 |
| `/usr/share/doc/vox-headless/{README.md,copyright}` | 文档 |

装上的行为（`postinst`）：建系统用户 `vox`（`adduser` 在才建）、把样例配置落到
`/var/lib/vox/settings.json`（**已存在就不碰**）、**启用** system 单元但**不启动**——
两条腿没密钥本来也只会空转，起不起都是如实行为。要立刻起：
`systemctl enable --now vox-headless`。用户单元那一档（推荐）装完自己照 §2.1 走，
或者把 `/usr/lib/systemd/user/vox-headless.service` 复制到 `~/.config/systemd/user/`。

**`Depends` 不手抄**：默认由 `dpkg-shlibdeps` 从二进制的 ELF NEEDED 现解。
交叉构建（`--target` ≠ 宿主）时它解不了目标架构的库，必须显式 `--depends`；
另外注意包名随发行版变——Ubuntu 24.04 上 ALSA 库叫 `libasound2t64`（shlibdeps 会产出这个），
Debian / Raspberry Pi OS 上叫 `libasound2`，给那些分发时照上面例子覆盖。

**可复现**：与 tar.gz 同一套纪律——三个 ar 成员（`debian-binary` / `control.tar.gz` /
`data.tar.gz`）各自 tar 钉死排序时间戳属主 + `gzip -n`，`ar rcD` 组装。
同一份源码 + 同一套工具链 → 同一个 sha256（连打两包实测相同）。

## 5. 还没做（**不许广告**）

- `file_config` 恒假：改 `settings.json` 不会热加载（要重启进程）。
- `background_service` 位仍是 `false(not_wired)`：unit 与打包这一轮落地了，但**位还没有检测者**
  （问 systemd 要状态得走 D-Bus；不拿"unit 文件在"当"服务在跑"的凭据）。
- `soft_aec` 位：判据 **B1–B4 全部就位**（这个构建恒编进去 / 采集与播放同不同卡 /
  采集率在不在支持集内 / AEC 工厂起不起得来——见 `platform::linux::soft_aec_unavailable_reason`）。
  今天开不开**取决于这台机器**：B2 要"缺省的采集口与播放口同属一张卡"，而 `default` 经
  PipeWire 桥时卡名认不出来（`card=-1`）⇒ 报 `false(unsupported)`；`default` 真的解析到
  一块声卡（裸板子的常态）这一位才可能开。
  **两处如实说**：① B2 看的是**缺省的那一对设备**，用户在设置里显式选的那一对不参与判定；
  ② 报 `unsupported` 的机器里有一部分其实是"认不出卡名"，不是"结构上做不到"。
  两处都要改进得动共享宿主层（`HostPorts::facts` 的形状），见 `src/platform/linux.rs` 的欠账注释。
  `hw_aec` 恒 `false(unsupported)`：没有任何手段探测一块会议麦的 AEC 芯片在不在。
- **启动提示只留在进程内的 runtime 账本里**：装配期发的那两条（打不开 ALSA /
  检测到 PipeWire 的 ALSA 桥）发生在挂日志出口**之前**，所以 **journal 里看不到**；
  而**无屏档今天还没有读它们的出口**——§3 那三条命令与 `--dry-run` 都不带 `notices`，
  控制面也没有这一格（桌面档有：`app/src-tauri/src/dto.rs` 把 notices 送前端）。
  要读得先把出口接上。这是**既有行为**（旧的 PipeWire 那条提示同样如此）。
- 没有 health / status HTTP 出口：今天的状态出口就是本文件 §3 的那两条命令 + journal。
- 没有 `Type=notify` / `WatchdogSec=` 支持（见 §2.3）。
- 虚拟麦 / 热键 / 托盘 / 悬浮字幕窗**整块不启动**（这四位在 `host_ceiling(linux_headless)` 之外，
  位恒 `false(unsupported)`）。

## 6. 跟桌面档的四处刻意差别

1. **音频后端不同**：无屏档 `vox-audio-alsa`（ALSA 直开），桌面档那一份是 PipeWire（在
   `app/src-tauri/src/platform/linux/audio.rs`）。按档位定、不做运行时探测切换（见开头那段与 `docs/plans/S4-C-ALSA.md` §6.2）。
2. **不引入 Tauri**（盒子装不了也不需要 GTK/WebKitGTK）。
3. **不启动热键 / 托盘 / 悬浮字幕窗**：起了也没人看（没有屏幕、没有键盘、没有 StatusNotifier 宿主）。
4. **不建虚拟麦节点**：无屏档的出口是声卡/网络，不给别的程序当麦克风。

源码地图、装配顺序与每一条的理由写在 `src/lib.rs` / `src/headless.rs` 的头注释里。
