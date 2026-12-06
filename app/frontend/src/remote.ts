import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import type { Caption } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";

// 别的机器推给本机的字（Kind.Remote）和「听懂别人」放在一起显示：都是别人说的话。
// 句子 ID 是对方那边编的，几个人同时说会撞，前面加上对方的机器身份。
export function asHeard(c: Caption): Caption {
  if (c.kind !== Kind.Remote) return c;
  const peer = c.peer ?? "";
  return { ...c, kind: Kind.Listen, id: `${peer}:${c.id}`, ref: c.ref ? `${peer}:${c.ref}` : c.ref };
}
