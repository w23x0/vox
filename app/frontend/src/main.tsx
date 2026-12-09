import { lazy, StrictMode, Suspense } from "react";
import ReactDOM from "react-dom/client";
import "./index.css";

// 同一份前端三个入口：主窗口加载 "/"，悬浮字幕窗加载 "/#overlay"（见 overlay.go），
// 本机字幕页由本机接口在 "/captions" 提供（浏览器 / OBS 里打开，不在 Wails 里）。各自按需加载。
const isOverlay = location.hash === "#overlay";
const isPage = location.pathname === "/captions";
if (isOverlay || isPage) document.documentElement.classList.add("overlay");
const Root = isPage ? lazy(() => import("./CaptionPage")) : isOverlay ? lazy(() => import("./Overlay")) : lazy(() => import("./App"));

ReactDOM.createRoot(document.getElementById("root") as HTMLElement).render(
  <StrictMode>
    <Suspense>
      <Root />
    </Suspense>
  </StrictMode>,
);
