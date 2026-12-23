# Vox App 后台

`app` 是独立的 Go 模块，对接系统的事都在这里：音频、全局热键、文字输出、渠道和密钥，以及运行插件。常驻程序是 [`voxd`](cmd/voxd/main.go)，主体在 [`desktop`](desktop)。前端在 [`ui/`](ui/README.md)，按需打开、关掉即退出，只向 `voxd` 要数据。具体用途在 [`plugins/`](plugins) 里，对接某个软件或服务。

系统的东西由 App 做好给所有插件用，插件不各做一份。播放和虚拟麦克风现在只有命令行工具 `voxpipe` 能用，还没开放给插件。

## 系统能力

- [音频](audio)使用 PulseAudio 或提供 `pipewire-pulse` 的 PipeWire。全局热键使用 [GlobalShortcuts portal](shortcuts)。
- [屏幕字幕](screen)由单独的小程序 `vox-screen` 显示，`voxd` 按需启动，两者放在同一个目录。编译需要 `libgtk-3-dev`、`libwebkit2gtk-4.1-dev` 和 `libgtk-layer-shell-dev`，没装时 `build.sh` 会跳过。样子和动态都在 [page.html](screen/page.html)。
- 文字输出送到剪贴板或当前窗口。Wayland 剪贴板用 `wl-copy`，自动粘贴还需要 `ydotool` 或 `wtype`。X11 使用 `xclip` 或 `xsel` 和 `xdotool`。
- 渠道、密钥和插件配置默认在 `~/.config/vox/`。插件自己的数据由插件保存，不放在这里。插件设置只放普通选项或凭证路径，启用插件就表示信任它，详见[本机插件接口](../docs/dev/plugins.md)。

## 组合输入、处理和输出

[`pipeline.StartPlan`](pipeline/pipeline.go) 接受一个 `Plan`。用 `Frames`、`Capture`、`Program` 或 `Microphone` 提供一路声音。用 `Translate` 指定处理模型，或通过 `Process.Open` 提供一份尚未启动的会话。传送原声需要显式选用 `Direct`。用 `To`、`Captions`、`Playback` 和 `VirtualMic` 分别配置去向。有限输入关闭后用 `Wait` 等待最后的输出，取消上下文或调用 `Stop` 会中断处理。

`Models` 的第二个参数传 `nil` 会枚举租户的可见模型。传入列表时只使用其中列出的模型，空列表表示没有可用模型。`voxpipe` 的文件模式只有在指定 `-tts` 时才录制译音，文件和设备输入不能混用。

`desktop.Core` 和 `voxpipe` 共用音频处理与交付。外部程序通过[插件接口](../docs/dev/plugins.md)接入：用户给插件选来源，现成的内容原样交付，来源是声音而插件要译文或译音时，用插件写明的模型翻一次。程序的原声只在本机翻译，不交给插件。
