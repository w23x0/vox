# Vox 前端

管理各个插件的总入口。它不认识任何具体插件，也不按某个插件安排布局。平时不常开，后台才常驻。怎么用见 [#11](https://github.com/w23x0/vox/issues/11)。

Electron + React + TypeScript，按需打开、关掉即退出，只通过本机 Unix 套接字向 `voxd` 要数据和事件。组件用 [coss ui](https://coss.com/ui)（`src/components/ui/`），配色取自 [T3 Code](https://github.com/pingdotgg/t3code)（`src/index.css`），深浅色和字体跟随系统。界面文案不出现 `voxd` 等内部程序名。

## 运行

```sh
# 编译 voxd 和插件到 app/bin/，打开窗口时会自动启动它。
# 改过 Go 代码要先 ./bin/voxd quit 再重编，改过插件还要重装
cd app && ./build.sh

cd app/ui
npm install
npm run dev        # Vite 开发服务 + Electron
# 或者构建后启动
npm run build
npm start
```

`npm run typecheck`、`npm run build` 会检查渲染层和 Electron 主进程/预加载脚本。如果 Linux 本机直接解压运行的 Electron 报 `chrome-sandbox` 权限错误（非打包环境、helper 不是 root 的 4755），开发时可临时用 `npm start -- --no-sandbox`；打包发布时应修正 SUID helper 或启用用户命名空间沙箱，不要默认关闭 Chromium 沙箱。插件页面的 iframe 沙盒、不同源和 CSP 是独立的一层，不依赖这个启动开关。

## 画面

右边只有两种样子。没在用时是“来源 → 去向 开始”，在用时是插件自己的内容，右上角停止。左边选插件，有内容发给别人时底部才出现暂停发送。

- `src/framework/use.tsx` 是开始和停止的全过程：补上缺的、启动、等插件说要什么、接来源。缺什么都在开始那张卡片（`src/views/StartCard.tsx`）里补，补完再按同一个开始。使用中途来的需求也用这张卡片。
- `src/framework/sources.ts` 管来源怎么记、怎么认回来，以及接上它还缺什么。
- 上次接的来源、上次用的时间存在窗口的 localStorage。发给别人的内容，去向和用户按开始时看到的不同就不会发，会再问一次。

## 和其他部分的接口

- `electron/` 负责窗口生命周期，打开时后台没在运行就启动它（关窗后后台继续运行，用 `voxd quit` 停止），并通过 `window.voxHost` 把 `voxd` 的请求和事件交给页面。可调用的方法见[本机插件接口](../../docs/dev/plugins.md#从-go-宿主调用)。
- `src/framework/app-state.tsx` 保存后台的最新状态，并提供各种调用。
- `src/framework/SandboxFrame.tsx` 和 `plugin-bridge.ts` 把插件页面装进沙盒，提供 `window.vox`。插件作者看到的接口见[自带页面](../../docs/dev/plugins.md#自带页面)。

只在 Linux 隔离环境（无头 sway）里跑过。真实桌面、麦克风、真实模型、macOS 和 Windows 都没测过。
