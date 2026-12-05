// 字幕观看平台（开发工具）的构建配置：单独出包到 viewer-dist/，不进桌面 App 的二进制。
// 由 app/cmd/voxview 在本机提供页面；见 app/view.sh。
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  root: "viewer",
  base: "./",
  plugins: [react()],
  build: { outDir: "../viewer-dist", emptyOutDir: true },
});
