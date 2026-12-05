import { lazy, StrictMode, Suspense } from "react";
import ReactDOM from "react-dom/client";
import "./index.css";

// 同一份前端两个窗口：主窗口加载 "/"，悬浮字幕窗加载 "/#overlay"（见 overlay.go）。
// 两边各自按需加载：悬浮窗不需要设置界面那套组件。
const isOverlay = location.hash === "#overlay";
if (isOverlay) document.documentElement.classList.add("overlay");
const Root = isOverlay ? lazy(() => import("./Overlay")) : lazy(() => import("./App"));

ReactDOM.createRoot(document.getElementById("root") as HTMLElement).render(
  <StrictMode>
    <Suspense>
      <Root />
    </Suspense>
  </StrictMode>,
);
