// 用官方 openai-node 的 OpenAIRealtimeWebSocket 连 Vox 的 /v1/realtime。
// 它用全局 WebSocket（Node 22 自带，和浏览器同一套 API），令牌走子协议 "openai-insecure-api-key.<key>"——
// 也就是浏览器里的连法。服务端必须回选 "realtime"，否则浏览器会直接断开握手。
//
// 准备：npm install openai；Vox 按 realtime_sdk.py 里的说明启动。
// 运行：node gateway/compatgw/testdata/realtime_sdk_browser.mjs http://127.0.0.1:18080/v1 "$(cat token)"
// （在装了 openai 的目录里跑，或设 NODE_PATH）

import OpenAI from 'openai';
import { OpenAIRealtimeWebSocket } from 'openai/realtime/websocket';

// openai-node 只要 baseURL 不是 ws: 开头，就一律改成 wss: 去连（buildRealtimeURL）。连本机明文的 Vox 时，
// 给 Realtime 用的 client 要把 baseURL 写成 ws://…/v1。
const [httpBase, apiKey] = process.argv.slice(2);
const baseURL = httpBase.replace(/^http/, 'ws');

function once(rt, type) {
  return new Promise((resolve, reject) => {
    rt.on(type, resolve);
    rt.on('error', reject);
  });
}

async function text() {
  const rt = new OpenAIRealtimeWebSocket({ model: 'echo' }, new OpenAI({ baseURL, apiKey }));
  await once(rt, 'session.created');
  if (rt.socket.protocol !== 'realtime') throw new Error(`selected subprotocol ${rt.socket.protocol}`);
  rt.send({ type: 'session.update', session: { type: 'realtime', output_modalities: ['text'] } });
  await once(rt, 'session.updated');
  rt.send({
    type: 'conversation.item.create',
    item: { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'hi from the browser path' }] },
  });
  let got = '';
  rt.on('response.output_text.delta', (e) => (got += e.delta));
  rt.send({ type: 'response.create' });
  const done = await once(rt, 'response.done');
  rt.close();
  if (got !== 'hi from the browser path' || done.response.status !== 'completed') throw new Error(`got ${got}`);
  console.log('subprotocol token + text: ok, selected protocol "realtime"');
}

async function badToken() {
  // 浏览器 API 拿不到握手的 HTTP 状态码（Vox 回的是 401），只能看到握手失败。
  const rt = new OpenAIRealtimeWebSocket({ model: 'echo' }, new OpenAI({ baseURL, apiKey: 'wrong' }));
  const err = await new Promise((resolve) => {
    rt.on('error', resolve);
    rt.on('session.created', () => resolve(null));
  });
  if (!err || !/non-101/.test(err.message)) throw new Error(`expected failed handshake, got ${err?.message ?? 'session.created'}`);
  console.log('subprotocol with wrong token: ok, handshake rejected');
}

await text();
await badToken();
console.log('ALL OK');
