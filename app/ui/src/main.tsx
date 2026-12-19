import { createRoot } from "react-dom/client";
import { App } from "@/App";
import "@/index.css";

const root = document.getElementById("root");
if (!root) throw new Error("找不到根节点");

document.documentElement.dataset.platform = window.voxHost.platform;
createRoot(root).render(<App />);
