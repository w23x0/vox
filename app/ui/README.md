# Vox 窗口前端

Electron + React + TypeScript 窗口，按需打开、关掉即退出，只通过本机 Unix 套接字向 `voxd` 要数据和事件。第一版只搭基础框架：窗口壳与布局槽位、页面/插件视图登记、coss ui 默认组件与主题变量、`voxd` 数据与事件桥、插件页面沙盒和窗口生命周期。

界面组件和颜色、圆角、字体变量来自 [coss ui](https://coss.com/ui) 默认组件与 neutral 变量（`src/components/ui/`、`src/index.css`），不另外做一套视觉风格。窗口不再显示 Electron 默认菜单；顶栏和原生标题栏控件合并，顶栏空闲区可拖动，右侧给系统窗口按钮留位，深浅色切换时标题栏底色和符号色跟随 coss 主题。界面文案不出现 `voxd` 等内部程序名。

## 运行

```sh
# 先在另一个终端编译并运行 voxd；插件编到 app/bin/plugins/，改过插件要重编、重装
cd app && ./build.sh && ./bin/voxd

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

## 边界

窗口只做宿主，不认识任何具体插件。插件页面按清单登记，插件作者看到的接口在[本机插件](../../docs/dev/plugins.md#自带页面)。

第一版没有渠道与密钥编辑，密钥目前用 `voxd key` 填写。

只在 Linux 隔离环境（Xvfb）里跑过。真实桌面、麦克风、真实模型、macOS 和 Windows 都没测过。
