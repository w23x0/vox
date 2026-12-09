import { useEffect, useMemo, useState } from "react";
import { CaptionScreen, pluginFeed, useCaptionFeed } from "./caption";

// 本机字幕页：http://127.0.0.1:8080/captions#token=<本机令牌>，给 OBS 浏览器源这类寄生在别的软件里的插件用。
// 和悬浮窗画同一份字幕、用同一份样式，只是经插件接口（/v1/plugin/captions）订阅。不碰 Wails 运行时。
// 令牌放在 # 后面：不会发给服务器，也就不进访问日志。
export default function CaptionPage() {
  const token = new URLSearchParams(location.hash.slice(1)).get("token") ?? "";
  const feed = useMemo(() => pluginFeed(location.origin, token), [token]);
  const { style, rec, now } = useCaptionFeed(feed);
  const [height, setHeight] = useState(window.innerHeight);

  useEffect(() => {
    const onResize = () => setHeight(window.innerHeight);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);

  if (!token) return <p style={{ color: "#888", font: "14px sans-serif", padding: 16 }}>地址后面要带上本机令牌：/captions#token=…（在 Vox 设置的「接口」页复制）</p>;
  if (!style) return null;
  return <CaptionScreen style={style} rec={rec} now={now} height={height} />;
}
