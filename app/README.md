# Vox 本机服务

`app` 单独编译。根模块的模型、选路和网关可以独立部署。这里有 `voxpipe`、音频、全局热键和可嵌入的 `desktop.Core`。图形窗口前端在 [`ui/`](ui/README.md)，按需打开、关掉即退出，只向 `voxd` 要数据。[`voxd`](cmd/voxd/main.go) 把 `desktop.Core` 跑成常驻后台宿主；语音输入 `dictate` 等具体应用在 [`plugins/`](plugins) 里，由宿主加载。

## 桌面原型撤下记录

2026-12-15 撤下的版本在 Git 提交 `85d1928`。更早的 Linux 原型在标签 `app-prototype-final`。

- 只用便笺收发文字时，也要到「翻译」页查找内容。界面把通用的信息收发绑在了单一功能上。
- 插件的常用操作混在安装、授权和卸载设置里。默认窗口中已有标签断行，语种代码和内部流编号直接露给用户。
- 便笺连发三句，插件页能看三句，悬浮层只留最后两句。多人抢话时读者可能错过还没读完的发言。显示条数不应决定底座交付哪些内容。
- 大量测试集中在开窗、关窗和穿透。它们能验证窗口行为，无法说明日常操作是否顺手、字幕是否读得完。维护两套外壳还分散了底座开发的精力。

当时只在隔离 Wayland 桌面试过。悬浮层依赖合成器支持 layer-shell，X11 路径未实测。Electron 复用测试虚拟键盘时曾崩溃，换键盘后通过，根因未确认。

## 保留的系统能力

- [音频](audio)使用 PulseAudio 或提供 `pipewire-pulse` 的 PipeWire。全局热键使用 [GlobalShortcuts portal](shortcuts)。宿主只有在写入自启项或生成热键注册文件时才需要提供启动命令。
- [dictate](plugins/dictate)是独立插件进程，通过宿主通用能力使用麦克风、识别、剪贴板 / 粘贴、通知和全局热键；支持整段和实时识别，实时中断后可重发整段，可能重复计费。Wayland 剪贴板用 `wl-copy`，自动粘贴还需要 `ydotool` 或 `wtype`。X11 使用 `xclip` 或 `xsel` 和 `xdotool`。
- 渠道、密钥和插件配置默认在 `~/.config/vox/`；dictate 自己的历史和可选的最近一段原始录音在插件数据目录（`$XDG_DATA_HOME/vox/dictate/`）。插件设置只放普通选项或凭证路径，宿主能力要由用户逐项授权，详见[本机插件接口](../docs/dev/plugins.md)。

## 组合输入、处理和输出

[`pipeline.StartPlan`](pipeline/pipeline.go) 接受一个 `Plan`。用 `Frames`、`Capture`、`Program` 或 `Microphone` 提供一路声音。用 `Translate` 指定处理模型，或通过 `Process.Open` 提供一份尚未启动的会话。传送原声需要显式选用 `Direct`。用 `To`、`Captions`、`Playback` 和 `VirtualMic` 分别配置去向。有限输入关闭后用 `Wait` 等待最后的输出，取消上下文或调用 `Stop` 会中断处理。旧 `Start`、`Listen` 和 `Speak` 设置仍可使用。

`Models` 的第二个参数传 `nil` 会枚举租户的可见模型。传入列表时只使用其中列出的模型，空列表表示没有可用模型。`voxpipe` 的文件模式只有在指定 `-tts` 时才录制译音，文件和设备输入不能混用。

`desktop.Core` 和 `voxpipe` 共用音频处理与交付。桌面宿主另行管理输入实例、配置快照、并发请求与逐项授权。程序原声只供选定的本机处理使用。外部程序通过[插件接口](../docs/dev/plugins.md)接入。现成的流可以直接交给被授权的去向。插件订阅也可以由宿主[按需求授权处理](../docs/dev/plugins.md#按订阅授权处理)，不必预先调用 `listen`。
