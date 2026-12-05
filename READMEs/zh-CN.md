# Vox

面向实时对话的桌面实时语音翻译器（**Windows** 与 **Linux**）。两条独立流水线同时运行：

| 流水线 | 输入 | 输出 |
| --- | --- | --- |
| **对外说话（Speak out）** | 你的麦克风 | 译音送入虚拟麦克风 + 实时字幕 |
| **听人说话（Listen in）** | 指定程序的音频 | 译音送耳机 + 实时字幕 |

基于 **Tauri 2 + React 19 + Rust**。界面负责配置与状态；音频采集、降噪、重采样、WebSocket 传输、快捷键与悬浮字幕窗口都落在 Rust 里，按平台分成两套外壳（Windows 是 `vox-*-win`，Linux 是 `vox-*-linux`）；内核（`vox-core` / `vox-net` / `vox-dsp`）平台无关。

English：[`../README.md`](../README.md) · 日本語：[`ja.md`](ja.md) · 한국어：[`ko.md`](ko.md) · Español：[`es.md`](es.md) · Français：[`fr.md`](fr.md) · Deutsch：[`de.md`](de.md)

## 适用范围

- **Windows**：「听人说话」的进程环回需 **Win11 / Server 2022（build 20348+）**。
- **Linux**：需要 **PipeWire**（主流发行版默认就是）。「听人说话」直接抓目标程序自己的音频流；虚拟麦克风就是一个 PipeWire sink（不用装任何东西）；Wayland 会话下悬浮窗走 XWayland 才能定位置顶；全局热键直读 `/dev/input`（evdev）。非 PipeWire 的音频栈不支持。
- 服务商——**阿里云百炼**、**Google Gemini**、**OpenAI Realtime**——每条流水线单独选择，各固定一个实时翻译模型。
- 「听人说话」翻成你选的语言（缺省中文）；源语言自动检测或手动指定。
- 阿里云百炼：在「服务商」设置里选地区——**国内站（北京）**或**国际站（新加坡）**。API Key 只在注册它的地区有效，海外账号要选国际站。环境变量 `VOX_ALIYUN_ENDPOINT` 可直接覆盖接入地址（例如工作空间专属的 `wss://…maas.aliyuncs.com`）。
- 界面语言：简体中文 / 日本語 / English，与翻译语言相互独立。
- 服务商 API Key 本地存储、按用户加密：Windows 用 **DPAPI**，Linux 用 **Secret Service**（gnome-keyring / KWallet，走 `keyring`）。
- 服务商元数据在 [`catalog/*.json`](../catalog/)，不进源码。

## 开发

前置：Windows 11 x64、Node.js `^20.19.0` 或 `>=22.12.0`、Rust stable（`x86_64-pc-windows-msvc`）、VS Build Tools（C++ 桌面）、WebView2，以及 API key（或前端 Mock，可不申请 Key）。OpenVR 绑定固定在 `vendor/openvr_sys`，普通版构建不需要 LLVM/Clang。

```powershell
cd app\ui
npm ci
npm run tauri:dev        # 完整桌面应用
npm run dev              # 仅 UI；打开 http://127.0.0.1:5183/?mock=1
```

## 构建安装包

```powershell
cd app\ui
npm run tauri:build      # 产物在 target/release/bundle/nsis/
```

发布别用 `cargo build --release`；若要手动构建二进制，需带上 custom-protocol 特性：

```powershell
cargo build --release -p vox --features custom-protocol

# 可选 SteamVR/OpenVR Overlay 构建
cargo build --release -p vox --features "custom-protocol,steamvr-overlay"
```

## 测试

```powershell
cargo test --workspace   # Rust，仓库根目录
npm run verify           # app/ui 内：类型检查、生产构建、a11y/disabled 检查
```

## 目录结构

```text
Vox/
├─ catalog/            # 服务商元数据：aliyun.json、gemini.json、gpt.json
├─ crates/
│  ├─ vox-core/        # 平台无关核心：设置、协议、状态机、用量
│  ├─ vox-net/         # WebSocket 传输
│  ├─ vox-dsp/         # RNNoise 降噪 + 重采样
│  ├─ vox-audio-win/   # WASAPI 采集/播放、进程回环、VB-CABLE
│  ├─ vox-input-win/   # 全局快捷键
│  └─ vox-overlay-win/ # Win32 透明字幕窗口
├─ app/
│  ├─ src-tauri/       # Tauri 层：命令、托盘、持久化、DPAPI
│  └─ ui/              # React 设置界面 + 浏览器 Mock
├─ docs/               # 索引：docs/README.md（架构/平台/协议/调研/计划）
└─ README.md
```

## 数据流

**Speak：** `mic → mono → RNNoise → gate → 16 kHz PCM → provider →（字幕 + 24 kHz 语音送 VB-CABLE）`

**Listen：** `loopback → mono → 16 kHz PCM → provider →（字幕 + 24 kHz 语音送耳机）`

两条流水线独立运行；`vox-core::Runtime` 是唯一真源。

## Contributing

Vox 刻意保持保守：核心范围固定，**外挂模块**是开放的扩展点——详见 **[`../CONTRIBUTING.md`](../CONTRIBUTING.md)**，包括计划中的 Discord 独立进程模块（`docs/protocols/DISCORD_PROTOCOL.md`，二期，尚未拍板）。

## 开发节奏与协作学习要求

本项目同时作为实战型学习项目，所有后续开发协作需遵守以下约定：

- **刻意放慢节奏**：不再盲目扩张原型或一次性堆砌大量代码与概念，确保每一步修改都能被真正理解。
- **不脱离实作**：结合实际功能开发与问题排查来学，不离开代码和真实需求空谈理论。
- **聚焦四类关键点**：每次协作只讲透与当前改动直接相关的少数知识点，重点覆盖 **核心概念、名词与模块边界、Debug 方法、功能取舍**。
- **先定边界再演进**：先明确项目真正要做的新功能与方向，再决定前期过度扩张模块的归档与清理，避免继续制造维护负担。

## Docs

`docs/architecture/ARCHITECTURE.md`、`docs/architecture/DECISIONS.md`、`docs/platform/SCOPE.md`、`docs/platform/LINUX.md`、`docs/protocols/QWEN_PROTOCOL.md`、`docs/protocols/GEMINI_PROTOCOL.md`、`docs/protocols/PROVIDER_CATALOG.md`、`docs/protocols/DISCORD_PROTOCOL.md`。

## License

MIT
