import { connect } from "./bridge.js";
import { ref, ViewFrame } from "./view.js";
import type { Workspace } from "./workspace.js";

const number = Number(new URL(window.location.href).searchParams.get("window"));
const message = document.getElementById("error")!;
function fail(error: unknown) {
  message.textContent = error instanceof Error ? error.message : String(error);
  message.hidden = false;
}
async function start() {
  const bridge = await connect();
  let frame: ViewFrame | undefined;
  let revision = -1;
  function update(w: Workspace) {
    if (w.revision < revision) return;
    revision = w.revision;
    for (const p of w.plugins) {
      const v = p.views.find(x => x.window === number && number > 0);
      const spec = p.manifest.views?.find(x => x.id === v?.view);
      if (!v || !spec) continue;
      if (!frame) {
        document.title = p.manifest.name + " · " + spec.name;
        frame = new ViewFrame(bridge, ref(v), spec, "window", fail);
        document.body.append(frame.frame);
      }
      void frame.update(v.revision);
      return;
    }
    frame?.close();
    frame = undefined;
  }
  bridge.onEvent(e => { if (e.name === "workspace") update(e.data as Workspace); });
  update(await bridge.call("workspace") as Workspace);
}
start().catch(fail);
