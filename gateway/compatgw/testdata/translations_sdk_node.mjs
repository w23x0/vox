// 用官方 openai-node 连 Vox 的 /v1/realtime/translations，打 echo 真测。不需要任何厂商密钥。
//
//  1. OpenAIRealtimeTranslationWS（openai-node 7.71 的翻译客户端，只支持 Node，底层是 `ws`）。
//     它硬性要求 https 的 baseURL，所以脚本在本进程里起一个 TLS 终结器（自签证书，openssl 现生成），
//     把 TLS 解开后原样转给本机明文的 Vox——只解 TLS，不改任何字节；客户端用 rejectUnauthorized:false 信任自签证书。
//  2. 浏览器连法：openai-node 没有浏览器版翻译客户端，浏览器只能用原生 WebSocket，令牌放子协议
//     "openai-insecure-api-key.<key>"（和 /v1/realtime 一样）。这里用 Node 22 自带的全局 WebSocket（同一套 API）。
//
// 准备：npm install openai ws；Vox 按 turns_sdk.py 里的说明启动（要有 echo16k profile）。
// 运行：node gateway/compatgw/testdata/translations_sdk_node.mjs http://127.0.0.1:18080/v1 "$(cat token)"
// （在装了 openai 的目录里跑，或设 NODE_PATH）

import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import net from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import tls from 'node:tls';
import OpenAI from 'openai';
import { OpenAIRealtimeTranslationWS } from 'openai/realtime/translations/ws';

const [httpBase, apiKey] = process.argv.slice(2);
const upstream = new URL(httpBase);
const RATE = 24000;

function tone(seconds) {
  const n = Math.floor(RATE * seconds);
  const b = Buffer.alloc(n * 2);
  for (let i = 0; i < n; i++) b.writeInt16LE(Math.round(8000 * Math.sin((2 * Math.PI * 440 * i) / RATE)), i * 2);
  return b;
}

function tlsTerminator() {
  const dir = mkdtempSync(join(tmpdir(), 'vox-tls-'));
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1', '-subj', '/CN=127.0.0.1',
    '-keyout', join(dir, 'key.pem'), '-out', join(dir, 'cert.pem')], { stdio: 'ignore' });
  const server = tls.createServer({ key: readFileSync(join(dir, 'key.pem')), cert: readFileSync(join(dir, 'cert.pem')) }, (s) => {
    const up = net.connect(Number(upstream.port), upstream.hostname);
    s.pipe(up).pipe(s);
    s.on('error', () => up.destroy());
    up.on('error', () => s.destroy());
  });
  rmSync(dir, { recursive: true });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve(server)));
}

async function sdk() {
  const proxy = await tlsTerminator();
  const baseURL = `https://127.0.0.1:${proxy.address().port}${upstream.pathname}`;
  const rt = await OpenAIRealtimeTranslationWS.create(new OpenAI({ baseURL, apiKey }), {
    model: 'echo16k',
    options: { rejectUnauthorized: false },
  });
  const errors = [];
  rt.on('error', (e) => errors.push(e));
  const created = await new Promise((resolve) => rt.on('session.created', resolve));
  if (created.session.type !== 'translation') throw new Error(`session.created: ${JSON.stringify(created)}`);
  rt.send({ type: 'session.update', session: { audio: { output: { language: 'ja' } } } });
  const updated = await new Promise((resolve) => rt.on('session.updated', resolve));
  if (updated.session.audio.output.language !== 'ja') throw new Error(`session.updated: ${JSON.stringify(updated)}`);

  let got = 0;
  rt.on('session.output_audio.delta', (ev) => {
    if (ev.sample_rate !== RATE || ev.format !== 'pcm16') throw new Error(`audio delta: ${JSON.stringify(ev)}`);
    got += Buffer.from(ev.delta, 'base64').length;
  });
  const sent = tone(1);
  for (let off = 0; off < sent.length; off += 9600) {
    rt.send({ type: 'session.input_audio_buffer.append', audio: sent.subarray(off, off + 9600).toString('base64') });
  }
  rt.send({ type: 'conversation.item.create', item: {} }); // 翻译会话不认，应回 error 事件
  await rt.finish({ timeoutMs: 10000 }); // 发 session.close，等到 session.closed 和正常关闭
  proxy.close();
  if (Math.abs(sent.length - got) > (RATE / 50) * 2) throw new Error(`audio back ${got}, sent ${sent.length}`);
  if (errors.length !== 1 || errors[0].error?.code !== 'unsupported_event') {
    throw new Error(`errors: ${errors.map((e) => e.message)}`);
  }
  console.log(`openai-node OpenAIRealtimeTranslationWS: ok, ${got} bytes back, unsupported event → error, finish() resolved after session.closed`);
}

async function browser() {
  const url = `${httpBase.replace(/^http/, 'ws')}/realtime/translations?model=echo16k`;
  const ws = new WebSocket(url, ['realtime', `openai-insecure-api-key.${apiKey}`]);
  const events = [];
  const closed = new Promise((resolve, reject) => {
    ws.onclose = (e) => resolve(e.code);
    ws.onerror = () => reject(new Error('websocket error'));
  });
  ws.onmessage = (m) => {
    const ev = JSON.parse(m.data);
    events.push(ev.type);
    if (ev.type === 'session.created') {
      ws.send(JSON.stringify({ type: 'session.input_audio_buffer.append', audio: tone(0.2).toString('base64') }));
      ws.send(JSON.stringify({ type: 'session.close' }));
    }
  };
  const code = await closed;
  if (ws.protocol !== 'realtime') throw new Error(`selected subprotocol ${ws.protocol}`);
  if (code !== 1000 || events.at(-1) !== 'session.closed' || !events.includes('session.output_audio.delta')) {
    throw new Error(`close ${code}, events ${events}`);
  }
  console.log(`browser-style WebSocket (token in subprotocol): ok, protocol=${ws.protocol}, ${events.length} events, close ${code}`);
}

await sdk();
await browser();
console.log('ALL OK');
