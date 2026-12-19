# Vox 窗口前端

Electron + React + TypeScript 窗口，按需打开、关掉即退出，只通过本机 Unix 套接字向 `voxd` 要数据和事件。第一版只搭基础框架：窗口壳与布局槽位、页面/插件视图登记、coss ui 默认组件与主题变量、`voxd` 数据与事件桥、插件页面沙盒和窗口生命周期。

界面组件和颜色、圆角、字体变量来自 [coss ui](https://coss.com/ui) 默认组件与 neutral 变量（`src/components/ui/`、`src/index.css`），不另外做一套视觉风格。窗口不再显示 Electron 默认菜单；顶栏和原生标题栏控件合并，顶栏空闲区可拖动，右侧给系统窗口按钮留位，深浅色切换时标题栏底色和符号色跟随 coss 主题。界面文案不出现 `voxd` 等内部程序名。

## 运行

```sh
# 先在另一个终端运行 voxd
cd app && go build -o bin/voxd ./cmd/voxd && ./bin/voxd

cd app/ui
npm install
npm run dev        # Vite 开发服务 + Electron
# 或者构建后启动
npm run build
npm start
```

`npm run typecheck`、`npm run build` 会检查渲染层和 Electron 主进程/预加载脚本。如果 Linux 本机直接解压运行的 Electron 报 `chrome-sandbox` 权限错误（非打包环境、helper 不是 root 的 4755），开发时可临时用 `npm start -- --no-sandbox`；打包发布时应修正 SUID helper 或启用用户命名空间沙箱，不要默认关闭 Chromium 沙箱。插件页面的 iframe 沙盒、不同源和 CSP 是独立的一层，不依赖这个启动开关。

## 目录

| 路径 | 作用 |
| --- | --- |
| `electron/main.ts` | 单窗口生命周期（关窗即退出、无托盘）、无默认菜单的标题栏控件、IPC、原生目录选择对话框 |
| `electron/preload.ts` | 通过 `contextBridge` 暴露 `window.voxHost`：调用 `voxd`、订阅事件、选目录、同步标题栏主题色 |
| `electron/voxd.ts` | `desktop.sock` 请求/回复；`events` 长连接推送和断线重连 |
| `src/framework/app-state.tsx` | React 状态：连接、`workspace`、`state`、视图调用和工作区操作 |
| `src/framework/slots.tsx` | 布局槽位登记（顶部、侧栏、右侧辅助区、底栏） |
| `src/framework/pages.ts` | 页面登记：固定核心页（信息流、插件管理、设置）和所有插件就绪视图 |
| `src/framework/theme.tsx` | 跟随系统/浅色/深色；把 coss 变量映射为 `--vox-*` 送进插件页面，并同步原生标题栏颜色 |
| `src/framework/plugin-bridge.ts` | 插件页面沙盒文档生成、CSP、注入 `window.vox` 桥接 |
| `src/components/PluginView.tsx` | 自带页面 iframe 装载、数据视图（无 HTML）通用渲染、错误提示 |
| `src/components/PageSources.tsx` | 页头「页面来源」和逐路 `viewSource` 授权 |
| `src/pages/` | 信息流、插件管理、设置、插件页面宿主 |

## 定位

窗口前端只做 Electron 宿主：窗口生命周期、布局槽位、通用宿主操作（目标语言、暂停外发、请求来源、插件管理与逐项能力授权、设置）和插件页面的装载与沙盒。具体应用功能由插件进程和插件自己的页面承担，前端不内置 `dictate` 或任何具体插件功能，也不按插件标识写死页面。`dictate` 和其他插件一样，只在启用且视图就绪后按插件清单动态登记。

## 接口约定

- **窗口到 `voxd`**：`electron/voxd.ts` 按 `app/desktop/instance_unix.go` 的规则找 `$XDG_RUNTIME_DIR/vox/desktop.sock`（没有时 `$TMPDIR/vox-<uid>`）。请求是一行 JSON `{method, params}` 和一行回复；事件连接发 `{method:"events"}` 后逐行收事件。主进程只用 Electron IPC 把调用和事件交给渲染层。
- **布局槽位**：`shell.header.start/center/end`、`shell.sidebar.top/navigation/bottom`、`shell.aside`、`shell.footer`。内置项（品牌、连接状态、暂停按钮、导航）也是通过槽位登记的；后续页面或模块用 `useRegisterSlot` 增加内容。连接状态显示为“后台已连接/后台未运行”，发送徽标区分“空闲 / 正在发送 N 路 / 外发已暂停”，暂停按钮固定在顶部且始终可见，不被页面选项或来源面板挤走。
- **页面登记**：固定核心页只有 `overview`（信息流）、`plugins`、`settings`。其他页面全部来自已启用且视图就绪的插件，按清单动态登记为 `plugin:<插件标识>`；`dictate` 也走同一套登记，前端没有内置 `dictate` 页面，也不写死 `vox.dictate`。多个视图在页头下方用页签切换；停用插件后入口消失，实例重启后自动重载。
- **插件页面沙盒**：`viewBundle` 返回的 HTML/CSS/Script 组装进 `srcdoc` iframe，带 `sandbox="allow-scripts"`（不带 `allow-same-origin`）和禁止网络的 CSP，因此与窗口不同源、没有 Node、存储、网络、本机文件和剪贴板。注入的 `window.vox` 提供 `onUpdate`、`send`、`interactive`、`mode="inline"`；默认拦下表单项提交，页面错误显示在页面上方，`Ctrl/Cmd K` 和 `Ctrl/Cmd ,` 按文档转给窗口。主题示例变量实时下发，不重载页面。
- **视图数据**：打开页面时取 `viewBundle` 和 `viewData`；工作区更新（`workspace` 事件里的 revision 变化）后重新取快照并推给页面。页面 `send` 转成 `viewEvent`，大小按后端限制 64 KiB 前检查；`viewSource` 授权结果直接回写 `workspace`。没有 HTML 的视图由 `DataView` 画出，允许逐路接入来源并显示插件 `value` 和各路快照。
- **窗口生命周期**：Electron 单实例；每个窗口只开一条事件连接，连接存在时 `voxd` 视窗口为打开；关掉窗口即退出应用，`voxd` 和插件继续运行。没有托盘。

## 第一版边界与验证

第一版提供基础框架和宿主通用操作（发送/暂停、个人目标语种、请求来源选择、插件安装/启停/设置/逐项能力授权、插件页面与数据视图、主题与宿主状态），不在这里重做翻译工作台、渠道与密钥编辑、所有业务页面或后端能力。

已验证：`npm run typecheck`、`npm run build`；在 Linux 上用隔离 Xvfb 下的真实 Electron 窗口（测试环境因 SUID helper 权限使用了 `--no-sandbox`）连接隔离配置的真实 `voxd`，实际装载真实 `vox.notebook`、`vox.dictate`、`vox.link`，以及数据视图、多页签和外部去向测试插件，验证了空闲/发送中/暂停状态、暂停时本机继续接收、目标语言下拉、插件页 `send`→进程→`view` 双向通信、主题和原生标题栏深浅同步、来源授权、能力授权、启停与侧栏动态登记、多页签切换、窄窗布局、关窗退出和断线重连；抓取 X 根窗口确认默认菜单栏已消失、原生窗口控件在顶栏右侧且深浅色跟随主题；另外检查了插件页面无法访问父页面、localStorage、网络、本地文件、剪贴板和默认表单提交。未验证：真实桌面/Wayland 交互、物理麦克风、程序声音、真实模型、macOS 和 Windows。
