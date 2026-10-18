//! 两条流水线的执行体。
//!
//! 每条流水线 = **一个工作线程 + 一条 WS 会话**。线程里干的事是死的：
//! 采集块 → 单声道 → 降噪 → 阀门 → 重采样到 16 kHz → 上传；
//! 收到的语音 → 播放汇，收到的文字 → 字幕轨。
//!
//! 平台相关的东西一律不在这里：socket、麦克风、扬声器、降噪、重采样全是
//! [`crate::ports`] / [`crate::cloud`] 里的 trait，由外壳通过 [`Deps`] 里的
//! **工厂**注入——每次 Start 都要全新的实例，所以传的是工厂而不是实例。
//!
//! 从旧版 `session.py` 照搬过来、不许"优化"掉的行为：
//! - 输入队列深度 8（约 160 ms），满了**丢最旧的**；只在第 1 次和每第 25 次时打警告。
//! - 阀门命令带单调序号，`seq <= last_gate_seq` 的直接扔（过期命令）。
//! - 阀门状态节流：状态变了、或者距上次上报满 200 ms，才报一次。
//! - `initial_gate_active` 在**会话线程里同步生效**，不靠后续命令补。
//! - Stop 先竖停止旗，启动流程每一步都看一眼；连接期间被停要**安静收尾**，
//!   不许冒出假"错误"。
//! - 没连上时来的音频**立刻丢**，绝不排队。

mod chain;
// 差分台（S4-B B0）：15 组配置的事件轨迹金样。跑在**重构前**的代码上，
// B2 之后必须一个字都不用改。它复用下面 `mod tests` 里的那批假件，所以那一批
// 的可见性一律放宽到 `pub(crate)`（只放宽可见性，不改任何一行函数体或断言）。
#[cfg(test)]
pub(crate) mod golden;

pub(crate) mod listen;
pub(crate) mod speak;

use std::collections::{HashMap, VecDeque};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use parking_lot::{Condvar, Mutex};

use crate::capability::HostFacts;
use crate::cloud::protocol::{pcm16_to_float, OUTPUT_SAMPLE_RATE};
use crate::cloud::{self, HotChange, Incoming, ServerEvent, Session, SessionParams, Transport};
use crate::composition::{
    Composition, Input, Op, Output, PlaybackRole, COMPOSITION_SCHEMA_VERSION,
};
use crate::event::{Notice, Pipeline, PipelineState};
use crate::gate::{GateConfig, GateState};
use crate::latency::LatencyTracker;
use crate::notice::{key, Msg};
use crate::ports::{
    Aec, AudioChunk, CaptureSource, CaptureTarget, Denoise, PlaybackSink, PortError, PortResult,
    Resample,
};
use crate::runtime::{PipelineCommand, PipelineControl, Runtime, SessionConfig, SubtitleUpdate};

use chain::{AecSkip, Chain, ChainScratch, DenoiseSkip};

// 计量那一行是**公共 API 的一部分**（`Runtime::op_timings` 把它交给控制面），
// 所以要从这里再往上抬一层，别逼调用方去摸私有的 `chain` 模块。
pub use chain::OpTiming;

/// 采集块长（ms）。20 ms 在 RNNoise / 重采样的 10 ms 粒度上对齐，
/// 同时把原来 40 ms 分块造成的平均等待减半。
pub const INPUT_BLOCK_MS: u32 = 20;
/// 输入最多积压 160 ms；满了丢最旧的，实时语音优先保新鲜而不是保完整。
pub const INPUT_QUEUE_SIZE: usize = 8;
/// 有意重连（换语言/音色，握手要重做）期间最多攒 3 秒音频，连上后补发，
/// 不丢话；超了照旧丢最旧的。
pub const HOLD_QUEUE_SIZE: usize = 3000 / INPUT_BLOCK_MS as usize;
/// 主循环一拍最多阻塞多久（ms）。也是 Stop 握手的最坏响应时间。
const POLL_MS: u32 = 5;
/// 阀门状态最多多久报一次（ms）。照抄旧版的 0.2 秒。
const GATE_THROTTLE_MS: u64 = 200;
/// 降噪只在这个采样率下有效（RNNoise 的原生率）。对不上就不降噪。
/// 判据在 `chain.rs::Chain::build` 里，报什么在 `Worker::report_denoise_degrade`。
const DENOISE_RATE: u32 = 48_000;
/// 软件回声消除支持的采集率。`sonora-aec3` 的公开块级面只驱得动 16 k 单频带与
/// 48 k 三频带（2 频带的 QMF 分频器在父 crate 里是 `pub(crate)`，S4-C 稿 §6.1-S3）。
///
/// 判据在 `chain.rs::Chain::build`（不在这几个率里就 `AecSkip::Rate`），
/// 实现自检用的是**同一份**常量（`vox_dsp::aec::SonoraAec::new`）——两份就会漂。
pub const AEC_RATES: [u32; 2] = [16_000, 48_000];
/// 一拍最多吃几条服务端消息，别让消息把音频处理饿死。
const MAX_MESSAGES_PER_TICK: usize = 32;
/// 一拍最多处理 4 个输入块，然后必须给下行消息机会，防止上行过载饿死字幕/译音。
const MAX_AUDIO_PER_TICK: usize = 4;
/// 队列健康度最多每 500 ms 推一次；首字/首声/一轮完成等里程碑会立即推。
const LATENCY_THROTTLE_MS: u64 = 500;

// --- 外壳注入的工厂 --------------------------------------------------------

/// WebSocket 工厂。每条会话一根新 socket。
pub type TransportFactory = Box<dyn Fn() -> Box<dyn Transport> + Send + Sync>;
/// 采集源工厂。麦克风和进程环回都走这个，具体抓谁看 [`CaptureTarget`]。
pub type CaptureFactory = Box<dyn Fn() -> Box<dyn CaptureSource> + Send + Sync>;
/// 播放汇工厂。只有要出声的会话才会调。
pub type PlaybackFactory = Box<dyn Fn() -> Box<dyn PlaybackSink> + Send + Sync>;
/// 降噪器工厂。造不出来（模型加载失败之类）就返回 `Err`，此时**降级为不降噪**，
/// 不让整条流水线挂掉。
pub type DenoiseFactory = Box<dyn Fn() -> PortResult<Box<dyn Denoise>> + Send + Sync>;
/// 重采样器工厂，参数是 (输入率, 输出率)。两个率相等时实现方应该给个直通的。
pub type ResampleFactory = Box<dyn Fn(u32, u32) -> Box<dyn Resample> + Send + Sync>;
/// 回声消除器工厂，参数是**采集率**。造不出来（采集率不在 `AEC_RATES` 里、分配失败）
/// 就返回 `Err`，此时**降级为不消回声**，不让整条流水线挂掉。
pub type AecFactory = Box<dyn Fn(u32) -> PortResult<Box<dyn Aec>> + Send + Sync>;
/// 网络出口工厂：pipe 名 → 一个"看起来像播放汇"的东西（f32 进、网络出）。
pub type NetOutFactory = Box<dyn Fn(&str) -> Box<dyn PlaybackSink> + Send + Sync>;

/// 流水线要用的一整套平台能力。外壳启动时装好，之后只读。
pub struct Deps {
    pub transport: TransportFactory,
    pub capture: CaptureFactory,
    pub playback: PlaybackFactory,
    /// `None` = 这个外壳不接媒体面（桌面/Android 今天就是这样）。
    pub net_out: Option<NetOutFactory>,
    pub denoise: DenoiseFactory,
    pub aec: AecFactory,
    pub resample: ResampleFactory,
}

// --- 一条会话的作业单 ------------------------------------------------------

/// 两条流水线的差别全压缩成这张作业单，由各自的 `plan()` 生成。
/// 骨架（[`Worker`]）只认作业单，不认 `Pipeline` 枚举，这样加一条流水线不用动骨架。
pub(crate) struct Plan {
    /// 抓谁的声音。
    pub target: CaptureTarget,
    /// 算子链装哪几节、按什么顺序——**清单的 `ops` 一比一照搬**。
    ///
    /// 这里**刻意没有**"装不装某一节"的布尔：那一格由清单说了算，链由
    /// [`Chain::build`]（`Worker::boot`）按这份顺序装。压成布尔等于在清单之外
    /// 再写一份答案，那正是要消灭的东西。
    pub chain_ops: Vec<Op>,
    /// 直通模式：不起云端会话、不开 WS，把闸门放行的原声直接推给播放汇。
    /// 对外说话关掉「翻译」时用；带云端的会话恒为 `false`。
    pub passthrough: bool,
    /// 收到的语音往哪放。`None` = 这条会话不出声（纯文字）。
    pub playback_device: Option<Option<String>>,
    /// 网络出口的 pipe 名（`None` = 这条腿不出网）。
    pub net_out: Option<String>,
    pub monitor_translation: bool,
    /// 认不认 `HotUpdate`。只有"对外说话"认。
    pub hot_update: bool,
    /// 协议参数。
    pub params: SessionParams,
}

impl Plan {
    /// 按 `SessionConfig` + **这台机器的事实**派活：先造清单（[`Composition::of`]，位为假的格子
    /// 语言 / 音色这些已经在 `Runtime::session_config` 里按流水线定好了，这里只管把平台侧的
    /// 活儿排出来。`facts` 只影响两处：哪一格进不进清单、虚拟麦的缺省设备。
    pub(crate) fn build(config: &SessionConfig, facts: &HostFacts) -> PortResult<Self> {
        Self::from(&Composition::of(config, facts)?)
    }

    /// 清单 → 作业单。**`Plan` 只能这么造**：清单是唯一的装配描述，没有第二条派生路径。
    pub(crate) fn from(composition: &Composition) -> PortResult<Self> {
        if composition.schema_version != COMPOSITION_SCHEMA_VERSION {
            return Err(PortError::new(format!(
                "unknown plan version: got {}, this core only accepts {COMPOSITION_SCHEMA_VERSION}",
                composition.schema_version
            )));
        }
        if let Err(errors) = composition.validate() {
            return Err(PortError::new(format!("invalid plan: {errors:?}")));
        }
        let target = match composition.r#in.first() {
            Some(Input::Mic { device, .. }) => CaptureTarget::Microphone(device.clone()),
            Some(Input::ProcessLoopback {
                executable,
                include_tree,
                ..
            }) => CaptureTarget::ProcessLoopback {
                executable: executable.clone(),
                include_tree: *include_tree,
            },
            Some(Input::NetIn { pipe, .. }) => CaptureTarget::Net { pipe: pipe.clone() },
            // 宿主喂进来的声音：插件宿主那一轮。
            Some(Input::HostFeed { .. }) => {
                return Err(PortError::new(
                    "plan input is not implemented yet (host_feed belongs to plugin-host phase)",
                ));
            }
            None => {
                return Err(PortError::user(
                    Msg::new(key::NO_CAPTURE_INPUT),
                    "plan has no input: the capture capability bit is off on this device",
                ))
            }
        };
        let session = composition.session.as_ref();
        Ok(Self {
            target,
            // 逐条照搬：建链的输入从这一刻起就是清单本身（顺序、`Resample` 的两个率、
            // `Gate` 的参数，全都不再被压成几个布尔）。
            chain_ops: composition.ops.clone(),
            // 直通 = 没有云端会话。
            passthrough: session.is_none(),
            // 主播放出口 = 非回听的那条 `playback`；清单里没有它 = 这条会话不出声（纯文字）。
            playback_device: composition.out.iter().find_map(|output| match output {
                Output::Playback { role, device, .. } if *role != PlaybackRole::Monitor => {
                    Some(device.clone())
                }
                _ => None,
            }),
            net_out: composition.out.iter().find_map(|output| match output {
                Output::NetOut { pipe, .. } => Some(pipe.clone()),
                _ => None,
            }),
            monitor_translation: composition.out.iter().any(|output| {
                matches!(
                    output,
                    Output::Playback {
                        role: PlaybackRole::Monitor,
                        ..
                    }
                )
            }),
            hot_update: session.is_some_and(|session| session.hot_update),
            // 直通清单里没有 `session`，而 `Plan.params` 在直通时**是死格**：不连云端就不发报文、
            // 不记用量，采样率也只由 provider 决定。这里给一份空参数，而不是回头偷偷读 `config`
            // ——`Plan` 只由清单构造。
            params: session
                .map(|session| session.params.clone())
                .unwrap_or_else(|| SessionParams::text_only(String::new(), String::new())),
        })
    }
}

// --- 引擎 ------------------------------------------------------------------

/// 收命令、管线程。[`Runtime`] 只跟它说"起/停/改"，剩下的它自己安排。
///
/// 和 `Runtime` 互相持有（`Runtime` 拿着 `Arc<dyn PipelineControl>` 指回来），
/// 这个环在进程活着期间是有意的；退出前调 [`PipelineEngine::shutdown`] 把线程收干净。
pub struct PipelineEngine {
    runtime: Runtime,
    deps: Arc<Deps>,
    workers: Mutex<HashMap<Pipeline, Handle>>,
}

/// 一个工作线程的把手。
struct Handle {
    session_id: u64,
    thread: JoinHandle<()>,
    inbox: Arc<Inbox>,
}

impl PipelineEngine {
    pub fn new(runtime: Runtime, deps: Deps) -> Arc<Self> {
        Arc::new(Self {
            runtime,
            deps: Arc::new(deps),
            workers: Mutex::new(HashMap::new()),
        })
    }

    /// 停掉所有还活着的会话并等它们收尾。退出前调一次。
    pub fn shutdown(&self) {
        let handles: Vec<Handle> = self.workers.lock().drain().map(|(_, h)| h).collect();
        for handle in handles {
            retire(handle);
        }
    }

    /// 起一条会话。同一条流水线已经有会话在跑就先把旧的收掉。
    fn start(&self, config: Box<SessionConfig>) {
        let pipeline = config.pipeline;
        let session_id = config.session_id;

        // 先把旧的摘出来，**在锁外面**收尾——收尾会回调 Runtime，Runtime 可能反手
        // 再派命令进来，握着锁 join 就是自锁。
        let stale = self.workers.lock().remove(&pipeline);
        if let Some(stale) = stale {
            retire(stale);
        }

        let plan = match Plan::build(&config, &self.runtime.host_facts()) {
            Ok(plan) => plan,
            Err(err) => {
                self.runtime.on_pipeline_failed(
                    pipeline,
                    session_id,
                    err.into_msg(key::SESSION_PLAN_INVALID),
                );
                return;
            }
        };

        let inbox = Arc::new(Inbox::default());
        let worker = Worker::new(
            self.runtime.clone(),
            Arc::clone(&self.deps),
            Arc::clone(&inbox),
            *config,
            plan,
        );
        let thread = thread::Builder::new()
            .name(format!("vox-{}", pipeline.label()))
            .spawn(move || worker.run())
            .expect("流水线线程起不来");
        self.workers.lock().insert(
            pipeline,
            Handle {
                session_id,
                thread,
                inbox,
            },
        );
    }

    /// 按会话号停。号对不上说明是过期的 Stop，忽略。
    fn stop(&self, session_id: u64) {
        let handle = {
            let mut workers = self.workers.lock();
            let pipeline = workers
                .iter()
                .find(|(_, h)| h.session_id == session_id)
                .map(|(p, _)| *p);
            match pipeline {
                Some(pipeline) => workers.remove(&pipeline),
                None => None,
            }
        };
        if let Some(handle) = handle {
            retire(handle);
        }
    }

    /// 把命令塞给持有这个会话号的线程。
    fn post(&self, session_id: u64, note: Note) {
        let workers = self.workers.lock();
        let Some(handle) = workers.values().find(|h| h.session_id == session_id) else {
            return;
        };
        let inbox = Arc::clone(&handle.inbox);
        drop(workers);
        inbox.post(note);
    }
}

/// 竖停止旗 → 叫醒线程 → 等它真收完。
///
/// 如果调用方**就是这个线程自己**，join 自己会死锁，所以只竖旗然后放手。
fn retire(handle: Handle) {
    handle.inbox.stop();
    if handle.thread.thread().id() == thread::current().id() {
        return;
    }
    let _ = handle.thread.join();
}

impl PipelineControl for PipelineEngine {
    fn apply(&self, cmd: PipelineCommand) -> PortResult<()> {
        match cmd {
            PipelineCommand::Start(config) => self.start(config),
            PipelineCommand::Stop { session_id } => self.stop(session_id),
            PipelineCommand::SetGateActive {
                session_id,
                seq,
                active,
            } => self.post(session_id, Note::GateActive { seq, active }),
            PipelineCommand::SetGateConfig {
                session_id,
                seq,
                config,
            } => self.post(session_id, Note::GateConfig { seq, config }),
            PipelineCommand::HotUpdate {
                session_id,
                target_language,
                voice,
            } => self.post(
                session_id,
                Note::Hot {
                    target_language,
                    voice,
                },
            ),
            PipelineCommand::SetTranslationAudio {
                session_id,
                voice,
                output_device,
            } => self.post(
                session_id,
                Note::TranslationAudio {
                    voice,
                    output_device,
                },
            ),
            PipelineCommand::SetMonitorTranslation {
                session_id,
                enabled,
            } => self.post(session_id, Note::MonitorTranslation { enabled }),
        }
        Ok(())
    }
}

// --- 信箱 ------------------------------------------------------------------

/// 引擎 → 工作线程的一条通知。Start/Stop 不走这里（那两个是线程的生死）。
enum Note {
    GateActive {
        seq: u64,
        active: bool,
    },
    GateConfig {
        seq: u64,
        config: GateConfig,
    },
    Hot {
        target_language: Option<String>,
        voice: Option<String>,
    },
    TranslationAudio {
        voice: Option<String>,
        output_device: Option<String>,
    },
    MonitorTranslation {
        enabled: bool,
    },
}

/// 工作线程的信箱：停止旗 + 通知队列 + 音频队列。一把锁管全部，持锁时间都是微秒级。
///
/// 采集回调跑在别人的线程（WASAPI 的），所以音频也从这里进。
#[derive(Default)]
struct Inbox {
    state: Mutex<InboxState>,
    wake: Condvar,
}

#[derive(Default)]
struct InboxState {
    stopping: bool,
    notes: VecDeque<Note>,
    audio: VecDeque<QueuedAudio>,
    dropped: u64,
    /// 已经走完全程的块数。丢帧率 = dropped / (processed + dropped)。
    processed: u64,
    /// 有意重连中：积压上限放宽到 `HOLD_QUEUE_SIZE`，重连完再放出去。
    holding: bool,
}

struct QueuedAudio {
    chunk: AudioChunk,
    enqueued_at: Instant,
}

#[derive(Debug, Clone, Copy)]
struct InboxStats {
    depth: usize,
    oldest_ms: u64,
    processed: u64,
    dropped: u64,
}

impl Inbox {
    /// 竖停止旗并叫醒线程。**先竖旗**是关键：启动流程每一步都会回头看这面旗，
    /// 不然连接期间被停会留下一个杀不掉的孤儿会话，麦克风一直往云端传。
    fn stop(&self) {
        self.state.lock().stopping = true;
        self.wake.notify_all();
    }

    fn stopping(&self) -> bool {
        self.state.lock().stopping
    }

    fn post(&self, note: Note) {
        let mut state = self.state.lock();
        if state.stopping {
            return;
        }
        state.notes.push_back(note);
        self.wake.notify_all();
    }

    /// 采集回调调这个。队列满了**丢最旧的**——宁可丢掉过时的话，也不能阻塞
    /// 音频驱动线程。警告只在第 1 次和每第 25 次时打，不然日志会被刷爆。
    fn push_audio(&self, chunk: AudioChunk) {
        let mut state = self.state.lock();
        if state.stopping {
            return;
        }
        let limit = if state.holding {
            HOLD_QUEUE_SIZE
        } else {
            INPUT_QUEUE_SIZE
        };
        if state.audio.len() >= limit {
            state.audio.pop_front();
            state.dropped += 1;
            let dropped = state.dropped;
            if dropped == 1 || dropped.is_multiple_of(25) {
                tracing::warn!(dropped, "输入队列满了，丢最旧的音频块（处理跟不上采集）");
            }
        }
        state.audio.push_back(QueuedAudio {
            chunk,
            enqueued_at: Instant::now(),
        });
        self.wake.notify_all();
    }

    fn set_holding(&self, holding: bool) {
        self.state.lock().holding = holding;
    }

    fn take_notes(&self) -> Vec<Note> {
        self.state.lock().notes.drain(..).collect()
    }

    fn take_audio(&self) -> Option<QueuedAudio> {
        self.state.lock().audio.pop_front()
    }

    fn has_audio(&self) -> bool {
        !self.state.lock().audio.is_empty()
    }

    fn stats(&self) -> InboxStats {
        let state = self.state.lock();
        InboxStats {
            depth: state.audio.len(),
            oldest_ms: state
                .audio
                .front()
                .map_or(0, |queued| queued.enqueued_at.elapsed().as_millis() as u64),
            processed: state.processed,
            dropped: state.dropped,
        }
    }

    /// 一块走完全程了。
    fn mark_processed(&self) {
        self.state.lock().processed += 1;
    }

    /// 处理了多少块、丢了多少块。测试拿它当"这一拍走完了"的信号。
    #[cfg(test)]
    pub(crate) fn counters(&self) -> (u64, u64) {
        let state = self.state.lock();
        (state.processed, state.dropped)
    }

    /// 可打断的等待，退避重连时用。返回 `true` 表示"别等了，要停了"。
    fn wait(&self, ms: u64) -> bool {
        let deadline = std::time::Instant::now() + Duration::from_millis(ms);
        let mut state = self.state.lock();
        loop {
            if state.stopping {
                return true;
            }
            if self.wake.wait_until(&mut state, deadline).timed_out() {
                return state.stopping;
            }
        }
    }

    /// 丢了多少块（测试和诊断用）。
    #[cfg(test)]
    fn dropped(&self) -> u64 {
        self.counters().1
    }
}

// --- 工作线程 --------------------------------------------------------------

#[derive(Debug, Clone, Copy)]
struct UploadedSpan {
    stream_start_sample: u64,
    stream_end_sample: u64,
    capture_start_ms: u64,
    capture_end_ms: u64,
}

/// 把服务端的 `audio_start_ms` 映射回本机采集时刻。只留最近两分钟，
/// 长会话也不会无限长；服务端 VAD 的回报远早于这个窗口。
#[derive(Debug)]
struct UploadTimeline {
    spans: VecDeque<UploadedSpan>,
    total_samples: u64,
    sample_rate: u32,
}

impl UploadTimeline {
    fn new(sample_rate: u32) -> Self {
        Self {
            spans: VecDeque::new(),
            total_samples: 0,
            sample_rate,
        }
    }

    fn reset(&mut self) {
        self.spans.clear();
        self.total_samples = 0;
    }

    fn push(&mut self, samples: usize, capture_start_ms: u64, capture_end_ms: u64) {
        if samples == 0 {
            return;
        }
        let start = self.total_samples;
        self.total_samples = self.total_samples.saturating_add(samples as u64);
        self.spans.push_back(UploadedSpan {
            stream_start_sample: start,
            stream_end_sample: self.total_samples,
            capture_start_ms,
            capture_end_ms: capture_end_ms.max(capture_start_ms),
        });
        let keep_after = self
            .total_samples
            .saturating_sub(self.sample_rate as u64 * 120);
        while self
            .spans
            .front()
            .is_some_and(|span| span.stream_end_sample < keep_after)
        {
            self.spans.pop_front();
        }
    }

    fn capture_time(&self, audio_offset_ms: u64) -> Option<u64> {
        let sample = audio_offset_ms.saturating_mul(self.sample_rate as u64) / 1000;
        let span = self
            .spans
            .iter()
            .find(|span| sample >= span.stream_start_sample && sample <= span.stream_end_sample)?;
        let stream_len = span
            .stream_end_sample
            .saturating_sub(span.stream_start_sample)
            .max(1);
        let capture_len = span.capture_end_ms.saturating_sub(span.capture_start_ms);
        let within = sample.saturating_sub(span.stream_start_sample);
        Some(
            span.capture_start_ms
                .saturating_add(capture_len.saturating_mul(within) / stream_len),
        )
    }
}

#[derive(Debug)]
struct TurnProbe {
    started_at_ms: u64,
    first_text_seen: bool,
    first_audio_seen: bool,
}

impl TurnProbe {
    /// 这一轮第一次见到文字：返回轮次起点（给端到端延迟用），之后一律 `None`。
    fn take_first_text(&mut self) -> Option<u64> {
        let first = !self.first_text_seen;
        self.first_text_seen = true;
        first.then_some(self.started_at_ms)
    }

    /// 同上，给译音用。
    fn take_first_audio(&mut self) -> Option<u64> {
        let first = !self.first_audio_seen;
        self.first_audio_seen = true;
        first.then_some(self.started_at_ms)
    }
}

#[derive(Debug, Clone, Copy)]
struct PlaybackProbe {
    turn_started_at_ms: u64,
    rendered_baseline: u64,
}

/// 某个播放汇里还压着多少毫秒没放出去。没开或率/声道是 0 时给 0。
///
/// **本函数是 `Worker::playback_queue_ms` 的逐字搬移**，差别只是从"只看主出口"
/// 变成"传进来的这一个"，返回值逐字相同 ⇒ 延迟快照一个数都不变。
fn sink_queue_ms(sink: &dyn PlaybackSink) -> u64 {
    let stats = sink.stats();
    if stats.sample_rate == 0 || stats.channels == 0 {
        return 0;
    }
    let frames = stats.queued_samples / stats.channels as usize;
    (frames as u64).saturating_mul(1000) / stats.sample_rate as u64
}

/// 关掉一个播放汇：先把积压的样本放掉再关，然后把槽位清空。
/// 连不上云端的失败变成给用户看的消息：密钥错 / 欠费 / 模型没权限这类**重连也没用的**，
/// 说清楚该去哪改（服务端原话在 `detail`）；其余只说"连不上"，诊断串当 `detail`。
fn connect_error(err: PortError) -> PortError {
    if err.user.is_none() && cloud::is_fatal_error(None, &err.message) {
        let explained = cloud::explain_error(None, &err.message);
        return PortError::user(explained, err.message);
    }
    err.at(key::CONNECT_FAILED)
}

fn close_sink(slot: &mut Option<Box<dyn PlaybackSink>>) {
    if let Some(mut sink) = slot.take() {
        sink.flush();
        sink.close();
    }
}

/// 节流判断：`force`（状态变了、或者是里程碑）一律放行；否则距上次上报满
/// `window_ms` 才放行。放行时顺手把"上次上报时刻"推到 `now`。
fn should_emit(last_emit: &mut u64, now: u64, force: bool, window_ms: u64) -> bool {
    if !force && now.saturating_sub(*last_emit) < window_ms {
        return false;
    }
    *last_emit = now;
    true
}

/// 一条会话的全部状态。除了 `Inbox`，这里的东西只被这一个线程碰，所以不用锁。
struct Worker {
    runtime: Runtime,
    deps: Arc<Deps>,
    inbox: Arc<Inbox>,
    config: SessionConfig,
    plan: Plan,

    session: Session,
    transport: Option<Box<dyn Transport>>,
    capture: Option<Box<dyn CaptureSource>>,
    sink: Option<Box<dyn PlaybackSink>>,
    monitor_sink: Option<Box<dyn PlaybackSink>>,
    net_sink: Option<Box<dyn PlaybackSink>>,
    /// （`Worker::boot` 里 `Chain::build`）。`Worker` 自己不再有第二份顺序。
    chain: Chain,
    /// 链的乒乓缓冲。建链时一次性给容量，热路径只写 `len`。
    scratch: ChainScratch,

    /// 阀门命令的序号闸。旧版初值 -1，这里用 `None` 表示"还没收过"。
    last_gate_seq: Option<u64>,
    /// 阀门状态节流：上次报的状态 + 上次报的时刻。
    last_gate_state: Option<GateState>,
    last_gate_emit: u64,
    last_gate_active: bool,
    /// 已经推给字幕轨的文字。服务端的 delta 是**累计整句**，得自己算增量。
    sent_text: String,
    /// 本轮有没有发过「终稿」（`done=true` 的字幕事件）。
    ///
    /// `response.done` 到达时拿它判断：这一轮是不是不声不响就结束了（服务端没发
    /// `.text.done`），要不要补一次收口。见 `ServerEvent::TurnDone` 那个分支。
    turn_sealed: bool,
    /// 汇报给账本的运行状态，去重用。
    reported: Option<PipelineState>,
    backoff: cloud::Backoff,
    /// 热更新落不了地（方言不收中途 session.update），主循环下一拍静默重连。
    reconnect_requested: bool,
    latency: LatencyTracker,
    last_latency_emit: u64,
    session_opened_at: u64,
    upload_timeline: UploadTimeline,
    turn_probe: Option<TurnProbe>,
    playback_probe: Option<PlaybackProbe>,
    fallback_speech_start: Option<u64>,
}

impl Worker {
    fn new(
        runtime: Runtime,
        deps: Arc<Deps>,
        inbox: Arc<Inbox>,
        config: SessionConfig,
        plan: Plan,
    ) -> Self {
        let session = Session::new_for(
            config.provider,
            config.api_key.clone(),
            plan.params.clone(),
            config.aliyun_endpoint.clone(),
        )
        .with_network(config.network.clone());
        let input_sample_rate = session.input_sample_rate();
        Self {
            runtime,
            deps,
            inbox,
            config,
            plan,
            session,
            transport: None,
            capture: None,
            sink: None,
            monitor_sink: None,
            net_sink: None,
            chain: Chain::empty(),
            scratch: ChainScratch::default(),
            last_gate_seq: None,
            last_gate_state: None,
            last_gate_emit: 0,
            last_gate_active: false,
            sent_text: String::new(),
            turn_sealed: false,
            reported: None,
            backoff: cloud::Backoff::new(),
            reconnect_requested: false,
            latency: LatencyTracker::default(),
            last_latency_emit: 0,
            session_opened_at: 0,
            upload_timeline: UploadTimeline::new(input_sample_rate),
            turn_probe: None,
            playback_probe: None,
            fallback_speech_start: None,
        }
    }

    fn pipeline(&self) -> Pipeline {
        self.config.pipeline
    }

    fn session_id(&self) -> u64 {
        self.config.session_id
    }

    fn now(&self) -> u64 {
        self.runtime.now_ms()
    }

    fn stopping(&self) -> bool {
        self.inbox.stopping()
    }

    /// 线程主体。启动 → 主循环 → 收尾，三段都能被停止旗打断。
    fn run(mut self) {
        match self.boot() {
            Ok(true) => self.pump(),
            // 启动过程中被 stop()：安静收尾，不冒假"错误"。
            Ok(false) => {}
            Err(err) => {
                if !self.stopping() {
                    self.runtime.on_pipeline_failed(
                        self.pipeline(),
                        self.session_id(),
                        err.into_msg(key::PIPELINE_FAILED),
                    );
                }
            }
        }
        self.teardown();
    }

    /// 起会话。返回 `Ok(false)` = 中途被停了，安静收尾。
    ///
    /// 顺序照抄旧版：连 socket → 开播放 → 开采集。每一步之前先看停止旗，
    /// 不然连接期间按停会留下孤儿。
    fn boot(&mut self) -> PortResult<bool> {
        if self.stopping() {
            return Ok(false);
        }
        self.report(PipelineState::Starting);

        // 直通（关翻译）模式不起云端会话；只有带翻译的会话才连 WS、开 24k 播放汇。
        if !self.plan.passthrough {
            let mut transport = (self.deps.transport)();
            let connect_started = Instant::now();
            let now = self.now();
            cloud::open(transport.as_mut(), &mut self.session, now).map_err(connect_error)?;
            self.latency
                .set_connect(connect_started.elapsed().as_millis() as u64);
            self.session_opened_at = self.now();
            self.upload_timeline.reset();
            if self.stopping() {
                transport.close();
                return Ok(false);
            }
            self.transport = Some(transport);

            // 出声的会话才开播放汇。内核推 24 kHz，设备率由外壳自己换。
            if let Some(device) = self.plan.playback_device.clone() {
                let mut sink = (self.deps.playback)();
                sink.open(device.as_deref(), OUTPUT_SAMPLE_RATE)
                    .map_err(|err| err.at(key::PLAYBACK_OPEN_FAILED))?;
                self.sink = Some(sink);
            }
            if self.plan.monitor_translation {
                self.set_monitor_translation(true);
            }
        }

        // 采集回调跑在音频驱动线程上，只往信箱里塞，绝不做重活。
        let inbox = Arc::clone(&self.inbox);
        let mut capture = (self.deps.capture)();
        let format = capture
            .start(
                &self.plan.target,
                INPUT_BLOCK_MS,
                Box::new(move |chunk| inbox.push_audio(chunk)),
            )
            .map_err(|err| err.at(key::CAPTURE_START_FAILED))?;
        self.capture = Some(capture);

        // 网络出口（媒体面）：第二个输出汇，与主播放并列。
        if let Some(pipe) = self.plan.net_out.clone() {
            let factory =
                self.deps.net_out.as_ref().ok_or_else(|| {
                    PortError::new("这台设备没接媒体面（外壳没注入 net_out 工厂）。")
                })?;
            let mut sink = factory(&pipe);
            let rate = if self.plan.passthrough {
                format.sample_rate
            } else {
                OUTPUT_SAMPLE_RATE
            };
            sink.open(None, rate)
                .map_err(|err| err.at(key::PLAYBACK_OPEN_FAILED))?;
            self.net_sink = Some(sink);
        }
        // 算子链按**清单**建：装哪几节、什么顺序、阀门建在哪个率上、降噪降级到
        // 哪一步，全由 `plan.chain_ops` 说。代码里不再有第二份"装不装"的答案。
        self.chain = Chain::build(
            &self.plan.chain_ops,
            &self.deps,
            format,
            self.session.input_sample_rate(),
        )
        .map_err(|err| err.at(key::CHAIN_BUILD_FAILED))?;
        // 初始开闸状态在线程里同步生效，不靠后续命令补（旧版的坑）。
        self.chain.set_gate_active(self.config.gate_active);
        // 降噪降级的那两句日志与那条通知由变体决定（两支路的可观察行为不一样）。
        self.report_denoise_degrade();
        // 回声消除同理，两态的可观察行为也不一样（R10：口径逐字照抄降噪）。
        self.report_aec_degrade();

        // 直通模式：把原声推给播放汇，源率就是采集率（外壳自己再换到设备率）。
        if self.plan.passthrough {
            // 直通清单里没有 `Resample`，链尾率就该是采集率。
            debug_assert_eq!(
                self.chain.out_rate(),
                format.sample_rate,
                "直通不做重采样，链尾率必须是采集率"
            );
            if let Some(device) = self.plan.playback_device.clone() {
                let mut sink = (self.deps.playback)();
                match sink.open(device.as_deref(), format.sample_rate) {
                    Ok(_) => self.sink = Some(sink),
                    Err(err) => {
                        tracing::warn!(error = %err, "原声输出设备打不开");
                        self.runtime.notify(
                            Notice::warning(err.into_msg(key::PASSTHROUGH_OUTPUT_FAILED))
                                .on(self.pipeline()),
                        );
                    }
                }
            }
        } else {
            // 有云端会话时，链尾就是喂给协议的那个率。
            debug_assert_eq!(
                self.chain.out_rate(),
                self.session.input_sample_rate(),
                "带翻译时链尾率必须是会话上行率"
            );
        }

        if self.stopping() {
            return Ok(false);
        }
        // 一律先报"待命"，之后由阀门状态驱动 Ready↔Active，免得两处判断打架。
        self.report(PipelineState::Ready);
        if !self.plan.passthrough {
            self.backoff.succeed();
            self.emit_latency(true);
        }
        Ok(true)
    }

    /// 降噪没装上时把原因报出去。**两支路的可观察行为不一样，别合并**：
    /// 采集率对不上只记一笔日志；降噪器造不出来要额外通知用户一句。
    ///
    /// 两句 `tracing::warn!` 与那条 [`Notice`] 的文本**逐字**照抄接线前的写法。
    /// 差分台抓的是 `Event` 流、抓不到 `tracing`（S4-B 稿 §9.3 的 O-4），
    /// 所以这两句由本函数 + 一条覆盖两支路的单测
    /// （`mod tests::the_two_denoise_degrades_report_differently`）兜住。
    fn report_denoise_degrade(&mut self) {
        let pipeline = self.pipeline();
        match self.chain.denoise_skip() {
            // 清单里压根没有降噪节，或者降噪节真的装上了：什么都不用说。
            None => {}
            Some(DenoiseSkip::Rate(rate)) => {
                tracing::warn!(rate = *rate, "采集率不是 48 kHz，跳过降噪");
            }
            // 降噪造不出来只是少一层处理，别把整条流水线拖死。
            Some(DenoiseSkip::Factory(err)) => {
                tracing::warn!(error = %err, "降噪器起不来，这次先不降噪");
                self.runtime
                    .notify(Notice::warning(Msg::new(key::DENOISE_DISABLED)).on(pipeline));
            }
        }
    }

    /// 回声消除没装上时把原因报出去。**口径逐字照抄 [`Self::report_denoise_degrade`]**
    /// （S4-C 稿 R10：两态的区别只照抄，不发明第一套）：采集率不是 AEC 支持的
    /// 16000 / 48000 只记一笔日志；工厂起不来要额外通知用户一句。
    ///
    /// 采集率那一支在产品上**走不到**：链上那个率由驱动协商（要 48 k），
    /// 32 k / 44.1 k 是别的板子的事。留着它是为了让"这一档在这台机器上不存在"
    /// 也有一句可查的话，而不是静默不消回声。
    fn report_aec_degrade(&mut self) {
        let pipeline = self.pipeline();
        match self.chain.aec_skip() {
            // 清单里压根没有 AEC 节，或者 AEC 节真的装上了：什么都不用说。
            None => {}
            Some(AecSkip::Rate(rate)) => {
                tracing::warn!(
                    rate = *rate,
                    supported = ?AEC_RATES,
                    "采集率不在回声消除支持的档位里，跳过回声消除"
                );
            }
            // 造不出来只是少一层处理，别把整条流水线拖死。
            Some(AecSkip::Factory(err)) => {
                tracing::warn!(error = %err, "回声消除器起不来，这次先不消回声");
                self.runtime
                    .notify(Notice::warning(Msg::new(key::AEC_DISABLED)).on(pipeline));
            }
        }
    }

    /// 汇报运行状态。同一个状态不重复报；被让位期间账本自己管状态，别乱报。
    fn report(&mut self, state: PipelineState) {
        if self.reported == Some(state) {
            return;
        }
        self.reported = Some(state);
        self.runtime
            .on_pipeline_state(self.pipeline(), self.session_id(), state);
    }

    /// 把延迟统计推给账本。
    ///
    /// `force` = 里程碑（连上了、一轮收尾）立即推；否则走 500 ms 节流，
    /// 别拿 25 Hz 的主循环把 UI 事件通道刷爆。账本那边对内容重复的快照
    /// 本来就不转发，这里的节流只是少做无谓的快照计算。
    ///
    /// 算子计量也挂在这个节流点上（`on_op_timings`）：`Chain::run` 的热路径只往
    /// 定长数组里写整数，**快照这一份 `Vec` 每 500 ms 才建一次**，与这个函数里
    /// 早就在做的 `RollingMetric::summary`（`collect()+sort`）同点同频。
    fn emit_latency(&mut self, force: bool) {
        let now = self.now();
        if !should_emit(&mut self.last_latency_emit, now, force, LATENCY_THROTTLE_MS) {
            return;
        }
        let stats = self.inbox.stats();
        let playback_queue_ms = self.playback_queue_ms();
        let snapshot = self.latency.snapshot(
            stats.depth,
            stats.oldest_ms,
            playback_queue_ms,
            stats.processed,
            stats.dropped,
        );
        self.runtime
            .on_latency(self.pipeline(), self.session_id(), snapshot);
        let timings = self.chain.timings();
        self.runtime
            .on_op_timings(self.pipeline(), self.session_id(), timings);
    }

    /// 播放汇里还压着多少毫秒没放出去。没开播放汇（纯文字会话）给 0。
    fn playback_queue_ms(&self) -> u64 {
        match self.sink.as_ref() {
            Some(sink) => sink_queue_ms(sink.as_ref()),
            None => 0,
        }
    }

    /// **半双工**：译音刚被推进播放汇，把门的压制窗口重新装满。
    ///
    /// 窗口 = 设备里还没放出来的毫秒（`stats().queued_samples` 量出来的真值）
    ///        + `half_duplex.tail_ms`（房间里的回声尾巴）。
    ///
    /// **为什么在 `push` 之后量**：量的是"这一刻起还要播多久"，所以必须是推完之后。
    /// **为什么在同一个 `&mut self` 上**：`handle_server_event` 与 `feed_chain` 同线程
    /// （都从 `Worker::pump` 来），零原子、零 `Arc`、零 `Cell`。
    /// **两条出声的路取大**：主出口 + 回听（回听也进系统默认设备，是真出声的）。
    ///
    /// 门没装半双工 → 第一句就返回，**桌面档一个整数都不多算**。
    fn mark_playing(&mut self) {
        let Some(tail_ms) = self.chain.echo_guard_tail_ms() else {
            return;
        };
        let mut ms = 0u64;
        if let Some(sink) = self.sink.as_ref() {
            ms = ms.max(sink_queue_ms(sink.as_ref()));
        }
        if let Some(sink) = self.monitor_sink.as_ref() {
            ms = ms.max(sink_queue_ms(sink.as_ref()));
        }
        self.chain
            .set_echo_guard_ms(ms.saturating_add(u64::from(tail_ms)));
    }

    /// 每拍探一次播放进度：渲染计数越过基线，就说明播放汇真的取走了译音，
    /// 记一次 `first_playback`（原始语音起点 → 首声被渲染线程取走的端到端延迟）。
    fn poll_playback(&mut self) {
        let Some(probe) = self.playback_probe else {
            return;
        };
        let Some(sink) = self.sink.as_ref() else {
            self.playback_probe = None;
            return;
        };
        // `>` 而不是 `>=`：基线是 0（比如 fake sink 不会动）时不误判。
        if sink.stats().rendered_samples > probe.rendered_baseline {
            self.latency
                .first_playback(self.now().saturating_sub(probe.turn_started_at_ms));
            self.playback_probe = None;
            self.emit_latency(true);
        }
    }

    /// 把这一拍攒下的通知全部消化掉。
    fn drain_notes(&mut self) {
        for note in self.inbox.take_notes() {
            self.handle_note(note);
        }
    }

    /// 主循环。一拍最多阻塞 `POLL_MS`，所以 Stop 最坏 5 ms 就能响应。
    fn pump(&mut self) {
        if self.plan.passthrough {
            self.pump_passthrough();
            return;
        }
        while !self.stopping() {
            self.drain_notes();
            if self.stopping() {
                return;
            }
            if std::mem::take(&mut self.reconnect_requested) && !self.reconnect(true) {
                return;
            }
            // 上行一次最多吃四块；即使 CPU 跟不上，也不能让下行字幕/译音饿死。
            let mut did_work = false;
            for _ in 0..MAX_AUDIO_PER_TICK {
                let Some(queued) = self.inbox.take_audio() else {
                    break;
                };
                did_work = true;
                let queue_ms = queued.enqueued_at.elapsed().as_millis() as u64;
                self.latency.input_queue(queue_ms);
                // 这块音频的采集墙钟窗口，用来把服务端的 `audio_start_ms`
                // （上传时间线上的偏移）映射回本机采集时刻。
                let now = self.now();
                let capture_end_ms = now.saturating_sub(queue_ms);
                let frames =
                    queued.chunk.samples.len() as u64 / queued.chunk.channels.max(1) as u64;
                let block_ms = frames.saturating_mul(1000) / queued.chunk.sample_rate.max(1) as u64;
                let capture_start_ms = capture_end_ms.saturating_sub(block_ms);
                self.feed_chain(&queued.chunk, capture_start_ms, capture_end_ms);
                self.inbox.mark_processed();
                if self.stopping() {
                    return;
                }
            }
            // 有上行工作或还有积压时，下行只做非阻塞排空；真正空闲才等 5 ms。
            let recv_timeout = if did_work || self.inbox.has_audio() {
                0
            } else {
                POLL_MS
            };
            if !self.drain_messages(recv_timeout) {
                // 连接掉了，走重连；重连也走不通就退出。
                if !self.reconnect(false) {
                    return;
                }
            }
            self.poll_playback();
            self.emit_latency(false);
        }
    }

    /// 直通循环：不起 WS、不收消息，只把闸门放行的原声一块块推给播放汇。
    /// 命令（切闸/换门）照常吃，但没有任何云端消息、延迟统计或重连。
    fn pump_passthrough(&mut self) {
        while !self.stopping() {
            self.drain_notes();
            for _ in 0..MAX_AUDIO_PER_TICK {
                let Some(queued) = self.inbox.take_audio() else {
                    break;
                };
                // 直通没有云端，也就没有上传时间线可言：起止时刻给 0，链尾那步
                // 不看它们（`feed_chain` 只在上传时用）。
                self.feed_chain(&queued.chunk, 0, 0);
                self.inbox.mark_processed();
                if self.stopping() {
                    return;
                }
            }
            if self.inbox.wait(POLL_MS as u64) {
                return;
            }
        }
    }

    /// 收服务端消息。返回 `false` 表示连接断了。
    ///
    /// 第一次用 `POLL_MS` 阻塞（这就是主循环的节拍），之后用 0 ms 把积压掏干净，
    /// 但设个上限，别让一屋子消息把音频饿死。
    fn drain_messages(&mut self, first_timeout: u32) -> bool {
        for i in 0..MAX_MESSAGES_PER_TICK {
            let timeout = if i == 0 { first_timeout } else { 0 };
            let Some(transport) = self.transport.as_mut() else {
                return false;
            };
            match transport.recv(timeout) {
                Ok(Some(Incoming::Text(text))) => self.handle_message(&text),
                Ok(Some(Incoming::Closed(reason))) => {
                    tracing::info!(reason = %reason, "对端关了连接");
                    // 额度用尽、密钥这类 close 重连一万次也是这个结果：说清楚
                    // 去哪儿改，然后封口，不然用户只看到它反复重连。
                    if let Some(explained) = cloud::explain_close(&reason) {
                        self.fail(explained);
                        return false;
                    }
                    return false;
                }
                // 超时了但连接还在：这一拍就是正常的安静。
                Ok(None) => return true,
                Err(err) => {
                    tracing::warn!(error = %err, "socket 读失败");
                    return false;
                }
            }
            if self.stopping() {
                return true;
            }
        }
        true
    }

    /// 断线重连。返回 `false` = 别再试了（被停了，或者是死错误）。
    ///
    /// `deliberate` = 我们自己要换参数（握手带新语言/音色）：首次不退避，
    /// 重连期间放宽输入积压（见 `HOLD_QUEUE_SIZE`），连上后补发而不是丢。
    fn reconnect(&mut self, deliberate: bool) -> bool {
        if deliberate {
            self.inbox.set_holding(true);
        }
        let ok = self.reconnect_inner(deliberate);
        if deliberate {
            self.inbox.set_holding(false);
        }
        ok
    }

    fn reconnect_inner(&mut self, deliberate: bool) -> bool {
        if self.stopping() {
            return false;
        }
        if let Some(mut transport) = self.transport.take() {
            transport.close();
        }
        self.session.on_disconnected();
        self.sent_text.clear();
        self.turn_sealed = false;
        // 半句作废：降噪的分帧缓冲与重采样缓冲里的零头都别带到下一条连接去。
        // **门不动**（INV-2）——`Chain::on_disconnect` 逐节决定清不清，理由见那里。
        self.chain.on_disconnect();
        self.report(PipelineState::Reconnecting);

        let mut immediate = deliberate;
        loop {
            let wait = if std::mem::take(&mut immediate) {
                0
            } else {
                self.backoff.fail()
            };
            if self.inbox.wait(wait as u64) {
                return false;
            }
            let mut transport = (self.deps.transport)();
            let now = self.now();
            match cloud::open(transport.as_mut(), &mut self.session, now) {
                Ok(()) => {
                    self.transport = Some(transport);
                    self.backoff.succeed();
                    // 新连接 = 新的服务端 input buffer：`audio_start_ms`（上传时间线
                    // 偏移）从这个 0 重新起步。不清的话，新会话的小偏移会落进旧
                    // 时间线的旧跨度里，映出旧会话的陈旧采集墙钟——轮次起点拿着
                    // 它去 `begin_turn`，server_vad / first_text / first_audio /
                    // turn_complete 全按几千毫秒前的起点算虚，而且旧跨度还没老化
                    // 出 120 s 窗口时这是一条静默错路，不落 fallback。断掉的半轮
                    // 同理作废：turn 探针与兜底起点不带着新连接。
                    self.upload_timeline.reset();
                    self.turn_probe = None;
                    self.playback_probe = None;
                    self.fallback_speech_start = None;
                    // 会话就绪从"这一次连接"起算（冷启动口径该值只记第一份，
                    // 见 `LatencyTracker::set_session_ready`；这里刷新起点是为了
                    // 首个 `session.updated` 迟到的重连，也能算对那一次就绪）。
                    self.session_opened_at = self.now();
                    self.report(PipelineState::Ready);
                    return true;
                }
                Err(err) => {
                    tracing::warn!(error = %err, attempt = self.backoff.attempt(), "重连失败");
                    // 密钥错、欠费、模型没权限：重连一万次也是这个结果。
                    if cloud::is_fatal_error(None, &err.message) {
                        self.fail(connect_error(err).into_msg(key::CONNECT_FAILED));
                        return false;
                    }
                }
            }
            if self.stopping() {
                return false;
            }
        }
    }

    /// 报失败并封口——之后不许再报状态，免得盖掉账本里的错误。
    fn fail(&mut self, message: Msg) {
        self.reported = Some(PipelineState::Failed);
        self.runtime
            .on_pipeline_failed(self.pipeline(), self.session_id(), message);
    }

    /// 一块采集音频走完全程。
    ///
    /// 链按 `plan.chain_ops` 的顺序跑（单声道 → 降噪 → **阀门** → 重采样；
    /// 降噪在阀门**前面**：干净的信号判起来准，不然空调声能把阀门顶开），
    /// 链尾**逐块**往下游送。块边界不许合并——合并会改上行帧的切分。
    ///
    /// 下游是谁由 `plan.passthrough` 决定：直通时是播放汇，否则是上传。
    ///
    /// `capture_start_ms` / `capture_end_ms` 是这块音频被采集的墙钟窗口，
    /// 传到底下好让 `UploadTimeline` 能把服务端的 `audio_start_ms` 映回采集时刻。
    fn feed_chain(&mut self, chunk: &AudioChunk, capture_start_ms: u64, capture_end_ms: u64) {
        // 入口块。清单说有 `Mono` 就混音（今天的 `chunk.to_mono()` 就在这儿，
        // 分配次数与接线前一样）；没装就原样搬（此时采集必是单声道，`Chain::build`
        // 校验过）。
        self.scratch.begin(chunk, self.chain.has_mono());
        // 按值拿回结果：调用方身上不挂着 `&mut self` 的借用，后面照常调 `&mut self`。
        let (out, status) = self.chain.run(&mut self.scratch);

        // 门这一拍没跑 = 降噪还在攒 480 帧的一帧（链上零块），或者链里压根没有门。
        // 两种都"这一拍什么也不用做"——与接线前那个"降噪没出货就整拍跳过"的
        // 早退是同一条判据。
        let Some(status) = status else {
            self.scratch.recycle(out);
            return;
        };
        self.emit_gate_status(status);
        self.track_local_gate(status);

        let passthrough = self.plan.passthrough;
        for block in out.blocks() {
            if passthrough {
                if let Some(sink) = self.sink.as_mut() {
                    sink.push(block);
                }
                if let Some(sink) = self.net_sink.as_mut() {
                    sink.push(block);
                }
            } else {
                self.upload(block, capture_start_ms, capture_end_ms);
            }
        }
        // 一段收尾了，把重采样缓冲里的零头挤出去，别让尾音卡在缓冲里。
        // 直通不冲尾巴：接线前的 `feed_passthrough` 里也没有这一段。
        if status.ended && !passthrough {
            let tail = self.chain.flush_resample();
            self.upload(&tail, capture_start_ms, capture_end_ms);
        }
        // 缓冲还回乒乓池（容量复用，本拍零分配）。
        self.scratch.recycle(out);
    }

    /// 记录本地阀门状态，并在上升沿打开流水线时兜底记一个"开始说话"起点。
    ///
    /// 只有 Speak 的本地门控需要这个兜底（它有一个会开合的真阀门）；Listen 的
    /// 常开门（`GateConfig::level(0.0)`）时刻都是 active，靠服务端 VAD 报
    /// SpeechStarted/Stopped 来定轮次。
    ///
    /// 判据取 `plan.hot_update`，**这一格是借来的**：清单里没有"这条腿要不要靠
    /// 本地门驱动轮次"这一项，`Op` 的四种里也没有。它今天成立，是因为那正好是
    /// Speak 为真、Listen 为假的既有标志——而 Listen 的门恒开，拿掉这个判断，
    /// Listen 会在第一块就 `begin_turn`，行为会变。归属见 S4-B 稿 §1.3 的 D 段与
    /// §9.1 的 RK-5：S4-C 若让 Listen 也用真门，必须回来重审这一格。
    fn track_local_gate(&mut self, status: crate::gate::GateStatus) {
        let rose = status.active && !self.last_gate_active;
        self.last_gate_active = status.active;
        if self.plan.hot_update && rose && self.turn_probe.is_none() {
            self.begin_turn(self.now());
            self.fallback_speech_start = Some(self.now());
        }
    }

    /// 打开一个新的轮次探针——首字/首声/一轮完成都以它的 `started_at_ms` 为基准。
    fn begin_turn(&mut self, started_at_ms: u64) {
        self.turn_probe = Some(TurnProbe {
            started_at_ms,
            first_text_seen: false,
            first_audio_seen: false,
        });
    }

    /// 当前轮次的起点；探针还没开时用调用方给的兜底时刻。
    fn turn_start(&self, fallback: u64) -> u64 {
        self.turn_probe
            .as_ref()
            .map(|p| p.started_at_ms)
            .unwrap_or(fallback)
    }

    /// 上传一段 16 kHz 单声道。
    fn upload(&mut self, samples: &[f32], capture_start_ms: u64, capture_end_ms: u64) {
        if samples.is_empty() {
            return;
        }
        let now = self.now();
        // 没握手时 `audio_frame` 给 `None`——没连上的音频直接丢，绝不排队。
        let Some(frame) = self.session.audio_frame(samples, now) else {
            return;
        };
        // 记下这段采样在上传时间线上的位置，好把服务端的 `audio_start_ms` 映回
        // 本机采集墙钟。上传采样率按 provider catalog 配置。
        self.upload_timeline
            .push(samples.len(), capture_start_ms, capture_end_ms);

        let send_started = self.now();
        if let Some(transport) = self.transport.as_mut() {
            if let Err(err) = transport.send(&frame) {
                tracing::warn!(error = %err, "音频帧发不出去");
                return;
            }
        }
        self.latency
            .upload_send(self.now().saturating_sub(send_started));
    }

    /// 阀门状态上报，带节流：状态变了、或者距上次满 200 ms，才报一次。
    /// 不节流的话 25 Hz 的 RMS 会把 UI 线程刷爆。
    fn emit_gate_status(&mut self, status: crate::gate::GateStatus) {
        let now = self.now();
        let changed = self.last_gate_state != Some(status.state);
        if !should_emit(&mut self.last_gate_emit, now, changed, GATE_THROTTLE_MS) {
            return;
        }
        self.last_gate_state = Some(status.state);
        self.runtime
            .on_gate_status(self.pipeline(), self.session_id(), status);
        // 闸开着就是"正在说话"，让面板上的灯跟着亮。
        let state = if status.active {
            PipelineState::Active
        } else {
            PipelineState::Ready
        };
        self.report(state);
    }

    /// 吃一条服务端消息。
    fn handle_message(&mut self, message: &str) {
        let parsed = self.session.on_messages(message);
        if parsed.is_empty() {
            // 解不开的 JSON：网络上的垃圾不该让流水线炸。
            tracing::debug!("收到解析不了的消息");
            return;
        }
        for parsed in parsed {
            self.handle_server_event(parsed);
        }
    }

    fn handle_server_event(&mut self, parsed: crate::cloud::ParsedEvent) {
        match parsed.event {
            ServerEvent::TextDelta { text, confirmed } => {
                let now = self.now();
                self.push_text(&text, false, confirmed.as_deref());
                if let Some(started) = self
                    .turn_probe
                    .as_mut()
                    .and_then(TurnProbe::take_first_text)
                {
                    self.latency.first_text(now.saturating_sub(started));
                    self.emit_latency(true);
                }
            }
            ServerEvent::TextDone { text } => {
                // done 是终稿，整句都算已确认，交给外层（如 ChatBox）发整行。
                self.push_text(&text, true, Some(text.as_str()));
                self.sent_text.clear();
                let now = self.now();
                if let Some(started) = self
                    .turn_probe
                    .as_mut()
                    .and_then(TurnProbe::take_first_text)
                {
                    self.latency.first_text(now.saturating_sub(started));
                }
            }
            ServerEvent::SourceDetected { language } => {
                self.runtime.on_source_detected(self.pipeline(), language);
            }
            ServerEvent::SourceTranscriptDelta { text } => {
                tracing::debug!(text = %text, "source transcript delta");
            }
            ServerEvent::AudioDelta { pcm } => {
                let samples = pcm16_to_float(&pcm);
                // 外放的译音就是 AEC 的参考信号：在进播放汇**之前**抄一份给它
                // （S4-C 稿 §5.1）。回听那一路（`monitor_sink`）**不抄**：它的输出
                // 不进本机麦克风，不构成回声路径，抄它只会往参考里掺一段假的回声。
                self.chain.push_playback_reference(&samples);
                if let Some(sink) = self.sink.as_mut() {
                    sink.push(&samples);
                }
                if let Some(sink) = self.monitor_sink.as_mut() {
                    sink.push(&samples);
                }
                if let Some(sink) = self.net_sink.as_mut() {
                    sink.push(&samples);
                }
                // 半双工：译音刚进播放汇 → 按"还要播多久"重新装满门的压制窗口。
                // 紧跟两次 `push` 之后**量**才对得上"这一刻起还要播多久"。
                self.mark_playing();
                let now = self.now();
                if let Some(started) = self
                    .turn_probe
                    .as_mut()
                    .and_then(TurnProbe::take_first_audio)
                {
                    self.latency.first_audio(now.saturating_sub(started));
                    self.emit_latency(true);
                }
                // 首声到齐就开始盯着播放汇，等渲染线程真的取走这些译音样本。
                if self.playback_probe.is_none() {
                    if let Some(sink) = self.sink.as_ref() {
                        self.playback_probe = Some(PlaybackProbe {
                            turn_started_at_ms: self.turn_start(now),
                            rendered_baseline: sink.stats().rendered_samples,
                        });
                    }
                }
            }
            ServerEvent::SpeechStarted { audio_start_ms, .. } => {
                let now = self.now();
                // 服务端的 `audio_start_ms` 是上传时间线上的偏移，映回本机采集墙钟。
                let start_ms = self
                    .upload_timeline
                    .capture_time(audio_start_ms)
                    .or_else(|| self.fallback_speech_start.take())
                    .unwrap_or(now);
                if self.turn_probe.is_none() {
                    self.begin_turn(start_ms);
                }
                let turn_start = self.turn_start(start_ms);
                self.latency.server_vad(now.saturating_sub(turn_start));
                self.emit_latency(true);
            }
            ServerEvent::SpeechStopped { .. } => {
                // 服务端说这轮说完了；本地没看见 SpeechStarted 的话，现在补一个起点。
                if self.turn_probe.is_none() {
                    let start_ms = self
                        .fallback_speech_start
                        .take()
                        .unwrap_or_else(|| self.now());
                    self.begin_turn(start_ms);
                }
            }
            ServerEvent::TurnDone { usage } => {
                self.runtime
                    .record_usage(&self.plan.params.model_name, &usage);
                // 服务端偶尔只发 `response.done`、不发 `.text.done`（解码器那边
                // `response.done` 直接把半句作废）。那样这一句就**永不定稿**：
                // 字幕轨丢不掉非定稿句（会越叠越长），ChatBox 也收不到终稿、
                // 长度基线跨轮残留。用最后的渲染值补一次收口。
                //
                // 正常路径上 `.text.done` 已经收过口（`turn_sealed`），补的这条不会发；
                // 就算发了，ChatBox 那边"终稿与刚发过的一行相同就不重发"也会兜住。
                if !self.turn_sealed && !self.sent_text.is_empty() {
                    let last = self.sent_text.clone();
                    self.push_text(&last, true, Some(&last));
                }
                self.turn_sealed = false;
                self.sent_text.clear();
                let now = self.now();
                if let Some(probe) = self.turn_probe.take() {
                    self.latency
                        .turn_complete(now.saturating_sub(probe.started_at_ms));
                }
                self.playback_probe = None;
                self.fallback_speech_start = None;
                self.emit_latency(true);
            }
            ServerEvent::SessionUpdated => {
                self.latency
                    .set_session_ready(self.now().saturating_sub(self.session_opened_at));
                self.emit_latency(true);
            }
            ServerEvent::Error { code, message } => {
                let explained = cloud::explain_error(code.as_deref(), &message);
                if cloud::is_fatal_error(code.as_deref(), &message) {
                    // 死错误：重连也是白搭，直接失败。
                    self.fail(explained);
                    self.inbox.stop();
                } else {
                    tracing::warn!(error = %explained, "服务端报错，继续跑");
                    self.runtime
                        .notify(Notice::warning(explained).on(self.pipeline()));
                }
            }
            ServerEvent::Other { event_type } => {
                tracing::trace!(event_type = %event_type, "没接过的事件");
            }
        }
    }

    /// 把文字推给字幕轨。
    ///
    /// 服务端的 delta 带的是**到目前为止的整句**。字幕轨现在也吃整句：它按**字**
    /// 求新旧整句的公共前缀，前缀里的字保留身份，改译只影响分歧点之后的部分
    /// （`SubtitleTrack::update_sentence`）。所以这里不需要把整句拆成增量。
    ///
    /// `delta` / `replace` 仍然要算——它们只用来**发事件**：外层订阅（如 VRChat
    /// ChatBox）做的是"整行替换推进"，按旧语义吃这两个字段。`confirmed`（不再会变的
    /// 那段完整句）也照旧单独透传，字幕轨拿它判断哪些字可以画成全不透明。
    fn push_text(&mut self, full: &str, done: bool, confirmed: Option<&str>) {
        if done {
            self.turn_sealed = true;
        }
        let (delta, replace) = match full.strip_prefix(self.sent_text.as_str()) {
            // 前缀延续：只发新增的后缀，外层按增量推进。
            Some(rest) => (rest.to_string(), false),
            // 服务端把句子重写了（改译、纠错）：整句重发一遍。
            // `replace=true` 让外层**整行替换**，前面的让它自己淡出——
            // 不替换的话前端 append 会把新句叠在旧句上，屏幕上叠出一坨字。
            None => (full.to_string(), true),
        };
        self.sent_text = full.to_string();
        if delta.is_empty() && !done {
            return;
        }
        // 给外部逐字推进的完整句：确认前缀优先；done 时回落到整句终稿。
        let for_external = confirmed.or_else(|| done.then_some(full));
        self.runtime.on_subtitle_sentence(
            self.pipeline(),
            self.session_id(),
            full,
            SubtitleUpdate {
                confirmed: for_external,
                done,
                delta: &delta,
                replace,
            },
        );
    }

    /// 吃一条引擎派来的通知。
    fn handle_note(&mut self, note: Note) {
        match note {
            Note::GateActive { seq, active } => {
                if !self.accept_seq(seq) {
                    return;
                }
                // 链里没有门就是静默忽略。
                self.chain.set_gate_active(active);
            }
            Note::GateConfig { seq, config } => {
                if !self.accept_seq(seq) {
                    return;
                }
                self.chain.set_gate_config(config);
                self.config.gate = config;
                // 换了门就得重新报一次状态，不然节流会把新门的第一拍吞掉。
                self.last_gate_state = None;
                self.last_gate_emit = 0;
            }
            Note::Hot {
                target_language,
                voice,
            } => {
                if !self.plan.hot_update {
                    return;
                }
                self.hot_update(target_language, voice);
            }
            Note::TranslationAudio {
                voice,
                output_device,
            } => {
                self.set_translation_audio(voice, output_device);
            }
            Note::MonitorTranslation { enabled } => {
                self.set_monitor_translation(enabled);
            }
        }
    }

    /// 即时开关本地回听。主输出已经是系统默认时不再开第二路，避免双重声音。
    /// 回听只是辅助功能，打开失败不拖垮正在工作的对外翻译主链路。
    fn set_monitor_translation(&mut self, enabled: bool) {
        // 直通（关翻译）没有译文，回听毫无意义，直接忽略。
        if self.plan.passthrough {
            return;
        }
        self.config.monitor_translation = enabled;
        self.plan.monitor_translation = enabled;
        if !enabled {
            close_sink(&mut self.monitor_sink);
            return;
        }
        if self.monitor_sink.is_some()
            || self.plan.playback_device.is_none()
            || self.plan.playback_device == Some(None)
        {
            return;
        }

        let mut sink = (self.deps.playback)();
        match sink.open(None, OUTPUT_SAMPLE_RATE) {
            Ok(_) => self.monitor_sink = Some(sink),
            Err(err) => {
                tracing::warn!(error = %err, "系统默认播放设备打不开，无法回听译音");
                self.runtime
                    .notify(Notice::warning(err.into_msg(key::MONITOR_FAILED)).on(self.pipeline()));
            }
        }
    }

    /// 序号闸：过期的阀门命令直接扔。
    ///
    /// 命令是在账本的写锁里编号的，到线程这边可能被后来的命令超车（比如快速
    /// 按放两下热键），只认更新的那条。
    fn accept_seq(&mut self, seq: u64) -> bool {
        if let Some(last) = self.last_gate_seq {
            if seq <= last {
                tracing::debug!(seq, last, "过期的阀门命令，扔了");
                return false;
            }
        }
        self.last_gate_seq = Some(seq);
        true
    }

    /// 换语言/换音色。走 `session.update` 热更新，**不重连**。
    fn hot_update(&mut self, target_language: Option<String>, voice: Option<String>) {
        let change = HotChange {
            target_language,
            // `voice` 是 `Option<Option<String>>`：外层 = 改不改，内层 = 改成啥。
            voice: voice.map(Some),
            clone_frequency: None,
        };
        self.send_hot_change(change);
    }

    /// 即时切换译文语音。协议模态、本地主输出和可选回听必须一起变，不能只改一半。
    fn set_translation_audio(&mut self, voice: Option<String>, output_device: Option<String>) {
        let playback_device = voice.as_ref().map(|_| output_device.clone());
        let playback_changed = self.plan.playback_device != playback_device;
        self.config.voice = voice.clone();
        self.config.output_device = output_device;

        if playback_changed {
            self.playback_probe = None;
            close_sink(&mut self.sink);
            close_sink(&mut self.monitor_sink);
            self.plan.playback_device = playback_device.clone();

            if let Some(device) = playback_device {
                let mut sink = (self.deps.playback)();
                match sink.open(device.as_deref(), OUTPUT_SAMPLE_RATE) {
                    Ok(_) => self.sink = Some(sink),
                    Err(err) => {
                        tracing::warn!(error = %err, "译文播放设备打不开");
                        self.runtime.notify(
                            Notice::warning(err.into_msg(key::TRANSLATION_OUTPUT_FAILED))
                                .on(self.pipeline()),
                        );
                    }
                }
            }
        }

        self.send_hot_change(HotChange {
            target_language: None,
            voice: Some(voice),
            clone_frequency: None,
        });

        // `set_monitor_translation` 会自行判断主输出是否存在以及是否已是默认设备。
        if self.config.monitor_translation {
            self.set_monitor_translation(true);
        }
    }

    fn send_hot_change(&mut self, change: HotChange) {
        if change.is_empty() {
            return;
        }
        let now = self.now();
        let before = self.session.params().clone();
        let frame = self.session.hot_update(&change, now);
        if frame.is_none()
            && self.session.params() != &before
            && self.session.hot_update_needs_reconnect()
        {
            self.reconnect_requested = true;
        }
        self.plan.params = self.session.params().clone();
        if let Some(frame) = frame {
            if let Some(transport) = self.transport.as_mut() {
                if let Err(err) = transport.send(&frame) {
                    tracing::warn!(error = %err, "热更新发不出去");
                }
            }
        }
    }

    /// 收尾。顺序反着来：先停采集（别再有新音频进来），再关 socket，最后关播放。
    fn teardown(&mut self) {
        if let Some(capture) = self.capture.as_mut() {
            capture.stop();
        }
        self.capture = None;
        if let Some(frame) = self.session.close_frame() {
            if let Some(transport) = self.transport.as_mut() {
                if let Err(err) = transport.send(&frame) {
                    tracing::warn!(error = %err, "session.close 发不出去");
                }
            }
        }
        if let Some(transport) = self.transport.as_mut() {
            transport.close();
        }
        self.transport = None;
        close_sink(&mut self.sink);
        close_sink(&mut self.monitor_sink);
        close_sink(&mut self.net_sink);
        // 链连同它的阀、降噪器、重采样器一起丢。
        self.chain = Chain::empty();
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::composition::HostKind;
    use crate::event::{Event, Severity};
    use crate::latency::LatencySnapshot;
    use crate::ports::{CaptureFormat, Clock, PortError, SecretStore};
    use crate::settings::{ListenTarget, Settings};
    use crate::usage::Stamp;
    use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

    const MODEL: &str = "qwen3.8-livetranslate-flash-realtime";
    /// 认中途 `session.update` 的方言（qwen3.8 不认，会走静默重连）。
    pub(crate) const HOT_MODEL: &str = "qwen3.5-livetranslate-flash-realtime";

    // --- 测试用的假件 ------------------------------------------------------

    /// 能手拨的时钟。节流测试要精确控制"过了多久"。
    pub(crate) struct TestClock {
        ms: AtomicU64,
    }

    impl TestClock {
        pub(crate) fn new() -> Self {
            Self {
                ms: AtomicU64::new(0),
            }
        }
        pub(crate) fn advance(&self, ms: u64) {
            self.ms.fetch_add(ms, Ordering::SeqCst);
        }
    }

    impl Clock for TestClock {
        fn now_ms(&self) -> u64 {
            self.ms.load(Ordering::SeqCst)
        }
        fn stamp(&self) -> Stamp {
            Stamp {
                unix_secs: 0,
                year: 2026,
                month: 8,
                day: 5,
            }
        }
    }

    /// 内存密钥库，免得测试去碰真的凭据存储。
    #[derive(Default)]
    pub(crate) struct MemoryStore {
        key: Mutex<Option<String>>,
        secrets: Mutex<std::collections::BTreeMap<String, String>>,
    }

    impl SecretStore for MemoryStore {
        fn load_api_key(&self) -> PortResult<Option<String>> {
            Ok(self.key.lock().clone())
        }
        fn store_api_key(&self, key: &str) -> PortResult<()> {
            *self.key.lock() = Some(key.to_string());
            Ok(())
        }
        fn clear_api_key(&self) -> PortResult<()> {
            *self.key.lock() = None;
            Ok(())
        }
        fn load_secret(&self, key: &str) -> PortResult<Option<String>> {
            Ok(self.secrets.lock().get(key).cloned())
        }
        fn store_secret(&self, key: &str, value: &str) -> PortResult<()> {
            self.secrets
                .lock()
                .insert(key.to_string(), value.to_string());
            Ok(())
        }
        fn clear_secret(&self, key: &str) -> PortResult<()> {
            self.secrets.lock().remove(key);
            Ok(())
        }
    }

    /// 一条连接的收件箱。
    type WireInbox = Arc<Mutex<VecDeque<Option<Incoming>>>>;
    /// 采集回调。
    type FeedFn = Box<dyn FnMut(AudioChunk) + Send>;

    /// 假 socket。收发都记账，收的消息由测试提前排好。
    #[derive(Default)]
    pub(crate) struct Wire {
        /// 发出去的帧。
        pub(crate) sent: Mutex<Vec<String>>,
        /// 每条连接一个收件箱。**不能共用**：同时跑两条流水线时，共用的队列
        /// 会被先轮到的那条抢走消息，测试就成了掷骰子。
        inboxes: Mutex<Vec<WireInbox>>,
        pub(crate) connects: AtomicU64,
        pub(crate) closes: AtomicU64,
        /// 前几次 connect 要失败（重连测试用）。
        fail_connects: AtomicU64,
        fatal_connect: AtomicBool,
        /// connect 挂在这儿不返回，用来做"连的时候被停了"。
        block_connect: AtomicBool,
        /// 有人正卡在 connect 里。
        connect_waiting: AtomicBool,
    }

    impl Wire {
        pub(crate) fn sent(&self) -> Vec<String> {
            self.sent.lock().clone()
        }
        /// 发出去的帧里有几条是音频。
        pub(crate) fn audio_frames(&self) -> usize {
            self.sent
                .lock()
                .iter()
                .filter(|f| f.contains("input_audio_buffer.append"))
                .count()
        }
        /// 领一个新收件箱，顺手登记进账里。
        pub(crate) fn open_inbox(&self) -> WireInbox {
            let inbox = Arc::new(Mutex::new(VecDeque::new()));
            self.inboxes.lock().push(Arc::clone(&inbox));
            inbox
        }
        /// 投给**最新那条**连接。测试里"当下活着的会话"就是最后连上的那条。
        fn deliver(&self, message: Incoming) {
            let inboxes = self.inboxes.lock();
            let inbox = inboxes.last().expect("还没人连上来").clone();
            drop(inboxes);
            inbox.lock().push_back(Some(message));
        }
        pub(crate) fn push_message(&self, json: impl Into<String>) {
            self.deliver(Incoming::Text(json.into()));
        }
        pub(crate) fn push_closed(&self) {
            self.deliver(Incoming::Closed("对端跑了".into()));
        }
    }

    /// 传输层的收件箱是不是都被掏空了。围栏（[`Rig::feed`] / [`ProbeRig::feed`]）
    /// 拿它当"排给这条会话的服务端消息已经进了 `handle_message`"的一半判据。
    ///
    /// 看的是**每一条**登记过的连接，不是只看最新那条：问的是"排出去的消息还有没有
    /// 没被处理的"，重连前那条连接上剩下的消息同样算数。
    fn wire_is_quiet(wire: &Wire) -> bool {
        wire.inboxes
            .lock()
            .iter()
            .all(|inbox| inbox.lock().is_empty())
    }

    /// `Wire` 的一个把手。工厂每次给一个新的把手：账是共享的，收件箱是自己的。
    pub(crate) struct WireHandle(Arc<Wire>, WireInbox);

    impl Transport for WireHandle {
        fn connect(&mut self, _request: &crate::cloud::ConnectRequest) -> PortResult<()> {
            self.0.connects.fetch_add(1, Ordering::SeqCst);
            // 卡在这儿一小会儿，模拟"握手要几百毫秒"这段窗口。
            //
            // 必须自己带超时：`Stop` 是握手式的（会 join 工作线程），要是死等
            // 测试线程来放行，两边就锁死了——真实的 socket 也是自带超时的。
            if self.0.block_connect.swap(false, Ordering::SeqCst) {
                self.0.connect_waiting.store(true, Ordering::SeqCst);
                thread::sleep(Duration::from_millis(120));
                self.0.connect_waiting.store(false, Ordering::SeqCst);
            }
            if self.0.fatal_connect.load(Ordering::SeqCst) {
                return Err(PortError::new("invalid api-key"));
            }
            if self.0.fail_connects.load(Ordering::SeqCst) > 0 {
                self.0.fail_connects.fetch_sub(1, Ordering::SeqCst);
                return Err(PortError::new("连不上"));
            }
            Ok(())
        }
        fn send(&mut self, text: &str) -> PortResult<()> {
            self.0.sent.lock().push(text.to_string());
            Ok(())
        }
        fn recv(&mut self, _timeout_ms: u32) -> PortResult<Option<Incoming>> {
            Ok(self.1.lock().pop_front().unwrap_or(None))
        }
        fn close(&mut self) {
            self.0.closes.fetch_add(1, Ordering::SeqCst);
        }
    }

    /// 假采集源。测试自己拿着回调往里灌音频。
    #[derive(Default)]
    pub(crate) struct Mic {
        started: Mutex<Option<CaptureTarget>>,
        pub(crate) stops: AtomicU64,
        rate: AtomicU64,
        feed: Mutex<Option<FeedFn>>,
        /// 开采集就失败（设备被占、没权限）。
        fail: AtomicBool,
    }

    impl Mic {
        fn new(rate: u32) -> Self {
            let mic = Self::default();
            mic.rate.store(rate as u64, Ordering::SeqCst);
            mic
        }
        /// 灌一块音频进流水线，模拟音频驱动线程的回调。
        pub(crate) fn emit(&self, samples: Vec<f32>) {
            let rate = self.rate.load(Ordering::SeqCst) as u32;
            if let Some(feed) = self.feed.lock().as_mut() {
                feed(AudioChunk {
                    samples,
                    sample_rate: rate,
                    channels: 1,
                });
            }
        }
        pub(crate) fn target(&self) -> Option<CaptureTarget> {
            self.started.lock().clone()
        }
    }

    pub(crate) struct MicHandle(Arc<Mic>);

    impl CaptureSource for MicHandle {
        fn start(
            &mut self,
            target: &CaptureTarget,
            _block_ms: u32,
            on_chunk: Box<dyn FnMut(AudioChunk) + Send>,
        ) -> PortResult<CaptureFormat> {
            if self.0.fail.load(Ordering::SeqCst) {
                return Err(PortError::new(
                    "microphone could not be opened: the device is held by another program",
                ));
            }
            *self.0.started.lock() = Some(target.clone());
            *self.0.feed.lock() = Some(on_chunk);
            Ok(CaptureFormat {
                sample_rate: self.0.rate.load(Ordering::SeqCst) as u32,
                channels: 1,
            })
        }
        fn stop(&mut self) {
            self.0.stops.fetch_add(1, Ordering::SeqCst);
            *self.0.feed.lock() = None;
        }
    }

    /// 假播放汇。记下放了多少样本、被 flush 过几次。
    #[derive(Default)]
    pub(crate) struct Speaker {
        pub(crate) opened: Mutex<Option<Option<String>>>,
        pub(crate) opens: AtomicU64,
        pub(crate) played: Mutex<Vec<f32>>,
        pub(crate) flushes: AtomicU64,
        pub(crate) closes: AtomicU64,
        /// 渲染线程累计「真正取走」的交错样本数。测试拨它模拟渲染前进。
        rendered: AtomicU64,
    }

    pub(crate) struct SpeakerHandle(Arc<Speaker>);

    impl PlaybackSink for SpeakerHandle {
        fn open(&mut self, device: Option<&str>, _source_rate: u32) -> PortResult<u32> {
            *self.0.opened.lock() = Some(device.map(str::to_string));
            self.0.opens.fetch_add(1, Ordering::SeqCst);
            Ok(48_000)
        }
        fn push(&mut self, samples: &[f32]) {
            self.0.played.lock().extend_from_slice(samples);
        }
        fn stats(&self) -> crate::ports::PlaybackStats {
            crate::ports::PlaybackStats {
                queued_samples: self.0.played.lock().len(),
                sample_rate: 48_000,
                channels: 1,
                rendered_samples: self.0.rendered.load(Ordering::SeqCst),
                dropped_samples: 0,
                device_latency_ms: 0,
            }
        }
        fn flush(&mut self) {
            self.0.flushes.fetch_add(1, Ordering::SeqCst);
            self.0.played.lock().clear();
        }
        fn close(&mut self) {
            self.0.closes.fetch_add(1, Ordering::SeqCst);
        }
    }

    /// 假降噪：原样返回，只记调用次数。用来验"降噪在阀门前面"这个顺序。
    #[derive(Default)]
    pub(crate) struct Dsp {
        pub(crate) denoise_calls: AtomicU64,
        pub(crate) resets: AtomicU64,
        /// 造降噪器就失败（模型文件没打包进去之类）。
        pub(crate) fail: AtomicBool,
        /// 回声消除那一节的账（差分台 W5 那四条场景读的就是这三格，全是**真调用**数出来的）：
        /// 工厂被叫到几次（`Chain::build` 先判采集率在不在 `AEC_RATES` 里，不在就**不叫**工厂）、
        /// 这一节真的跑了几拍、断线重来清了几次流状态。
        pub(crate) aec_builds: AtomicU64,
        pub(crate) aec_calls: AtomicU64,
        pub(crate) aec_resets: AtomicU64,
    }

    pub(crate) struct DenoiseHandle(Arc<Dsp>);

    impl Denoise for DenoiseHandle {
        fn process(&mut self, samples: &[f32]) -> Vec<f32> {
            self.0.denoise_calls.fetch_add(1, Ordering::SeqCst);
            samples.to_vec()
        }
        fn reset(&mut self) {
            self.0.resets.fetch_add(1, Ordering::SeqCst);
        }
    }

    /// 假回声消除：直通。这个假件**不记账**（`ProbeRig` 用；INV-1 只数降噪 / 重采样两节）。
    /// 差分台那边要数它，用的是 [`AecHandle`]。
    pub(crate) struct AecPassThrough;

    impl Aec for AecPassThrough {
        fn process(&mut self, capture: &[f32]) -> Vec<f32> {
            capture.to_vec()
        }
        fn push_reference(&mut self, _samples: &[f32]) {}
        fn reset(&mut self) {}
    }

    /// 假回声消除：直通 + 记账（`Dsp` 里那三格）。与 [`DenoiseHandle`] 同形。
    ///
    /// 直通 = 不改一个样本，所以差分台那 16 份既有金样的轨迹**一个字都不动**；
    /// 三格计数只出现在 W5 新加的那四条场景的 `# aec` 段里（既有 16 份不渲染它）。
    pub(crate) struct AecHandle(Arc<Dsp>);

    impl Aec for AecHandle {
        fn process(&mut self, capture: &[f32]) -> Vec<f32> {
            self.0.aec_calls.fetch_add(1, Ordering::SeqCst);
            capture.to_vec()
        }
        fn push_reference(&mut self, _samples: &[f32]) {}
        fn reset(&mut self) {
            self.0.aec_resets.fetch_add(1, Ordering::SeqCst);
        }
    }

    /// 假重采样：按整数比抽点，长度确实会变，好验调用方没假设长度守恒。
    pub(crate) struct Decimate {
        step: usize,
    }

    impl Resample for Decimate {
        fn process(&mut self, samples: &[f32]) -> Vec<f32> {
            samples.iter().step_by(self.step).copied().collect()
        }
        fn flush(&mut self) -> Vec<f32> {
            Vec::new()
        }
        fn reset(&mut self) {}
    }

    // --- 链重建探针（INV-1 用；差分台共用的假件一个都不动）----------------

    /// 数"算子链被建了几次"：降噪/重采样两个工厂各被叫到几次、造出来的第几号
    /// 实例真的被 `process` 叫到过。
    ///
    /// **不复用上面的 `Dsp`**：那份是 15 份金样的输入，动了就毁掉"金样一字不改"
    /// 这条纪律。这里的探针只服务 INV-1 那一条用例。
    #[derive(Default)]
    struct ChainBuilds {
        denoise: AtomicU64,
        resample: AtomicU64,
        /// 真的 `process` 过音频的实例号（造出来但一块都没过的，不记）。
        denoise_seen: Mutex<Vec<u64>>,
        resample_seen: Mutex<Vec<u64>>,
    }

    impl ChainBuilds {
        fn seen(&self, list: &Mutex<Vec<u64>>, which: u64) {
            let mut seen = list.lock();
            if !seen.contains(&which) {
                seen.push(which);
            }
        }
    }

    struct ProbeDenoise(Arc<ChainBuilds>, u64);

    impl Denoise for ProbeDenoise {
        fn process(&mut self, samples: &[f32]) -> Vec<f32> {
            self.0.seen(&self.0.denoise_seen, self.1);
            samples.to_vec()
        }
        fn reset(&mut self) {}
    }

    struct ProbeResample {
        step: usize,
        builds: Arc<ChainBuilds>,
        which: u64,
    }

    impl Resample for ProbeResample {
        fn process(&mut self, samples: &[f32]) -> Vec<f32> {
            self.builds.seen(&self.builds.resample_seen, self.which);
            samples.iter().step_by(self.step).copied().collect()
        }
        fn flush(&mut self) -> Vec<f32> {
            Vec::new()
        }
        fn reset(&mut self) {}
    }

    /// 一套装好的引擎 + **数得清链建了几次**的假件。别的都与 [`Rig`] 一样。
    struct ProbeRig {
        engine: Arc<PipelineEngine>,
        runtime: Runtime,
        wire: Arc<Wire>,
        mic: Arc<Mic>,
        speaker: Arc<Speaker>,
        builds: Arc<ChainBuilds>,
        events: Arc<Mutex<Vec<Event>>>,
    }

    impl ProbeRig {
        fn new() -> Self {
            let clock = Arc::new(TestClock::new());
            let runtime = Runtime::new(Settings::default(), Arc::clone(&clock) as Arc<dyn Clock>);
            runtime.set_host_facts(HostFacts::all_wired(HostKind::Windows));
            runtime.set_secret_store(Arc::new(MemoryStore::default()));
            runtime.set_api_key("sk-test");
            // 手动闸门 + 初始关着：这样"开闸"这条 `Note` 的效果（开始上传）
            // 才是可观察的，用例才不是靠"通知全被丢掉"变绿。有音色与出口设备，
            // 于是开关译文语音 / 回听这两条 `Note` 也有可观察的效果。
            runtime.update_settings(|settings| {
                settings.speak.activation_mode = crate::catalog::ActivationMode::Hold;
                settings.speak.voice = "Tina".to_string();
                settings.speak.output_device = Some("CABLE Input".to_string());
                // 本例钉"通知不重建链、不重连"，得用认热更新的方言。
                settings.speak.model_name = HOT_MODEL.to_string();
            });

            let events = Arc::new(Mutex::new(Vec::new()));
            let sink = Arc::clone(&events);
            runtime.add_listener(Arc::new(move |event: &Event| {
                sink.lock().push(event.clone());
            }));

            let wire = Arc::new(Wire::default());
            let mic = Arc::new(Mic::new(48_000));
            let speaker = Arc::new(Speaker::default());
            let builds = Arc::new(ChainBuilds::default());

            let deps = Deps {
                transport: {
                    let wire = Arc::clone(&wire);
                    Box::new(move || {
                        let inbox = wire.open_inbox();
                        Box::new(WireHandle(Arc::clone(&wire), inbox)) as Box<dyn Transport>
                    })
                },
                capture: {
                    let mic = Arc::clone(&mic);
                    Box::new(move || {
                        Box::new(MicHandle(Arc::clone(&mic))) as Box<dyn CaptureSource>
                    })
                },
                playback: {
                    let speaker = Arc::clone(&speaker);
                    Box::new(move || {
                        Box::new(SpeakerHandle(Arc::clone(&speaker))) as Box<dyn PlaybackSink>
                    })
                },
                denoise: {
                    let builds = Arc::clone(&builds);
                    Box::new(move || {
                        let which = builds.denoise.fetch_add(1, Ordering::SeqCst);
                        Ok(Box::new(ProbeDenoise(Arc::clone(&builds), which)) as Box<dyn Denoise>)
                    })
                },
                net_out: None,
                // 这一档的清单会装上 `Op::Aec`（`all_wired` 那档 + 缺省开的
                // `speak.aec`），但 INV-1 只数降噪 / 重采样两节，探针不给它加一格。
                aec: Box::new(|_rate| Ok(Box::new(AecPassThrough) as Box<dyn Aec>)),
                resample: {
                    let builds = Arc::clone(&builds);
                    Box::new(move |input, output| {
                        let which = builds.resample.fetch_add(1, Ordering::SeqCst);
                        Box::new(ProbeResample {
                            step: (input / output).max(1) as usize,
                            builds: Arc::clone(&builds),
                            which,
                        }) as Box<dyn Resample>
                    })
                },
            };

            let engine = PipelineEngine::new(runtime.clone(), deps);
            runtime.set_control(Arc::clone(&engine) as Arc<dyn PipelineControl>);
            Self {
                engine,
                runtime,
                wire,
                mic,
                speaker,
                builds,
                events,
            }
        }

        /// 从**账本**这头起会话（`Rig::start` 那种绕法会让账本里的会话号停在 0，
        /// 于是 `on_gate_status` 这类回调全被丢掉；这条用例要看门开合，必须走
        /// 账本）。
        fn start(&self) -> u64 {
            self.runtime.start(Pipeline::Speak);
            self.wait_until(|| self.mic.target().is_some());
            self.engine
                .workers
                .lock()
                .get(&Pipeline::Speak)
                .map(|handle| handle.session_id)
                .expect("起完该有把手")
        }

        fn wait_until(&self, mut cond: impl FnMut() -> bool) {
            let deadline = std::time::Instant::now() + Duration::from_secs(5);
            while std::time::Instant::now() < deadline {
                if cond() {
                    return;
                }
                thread::sleep(Duration::from_millis(1));
            }
            panic!("等超时了");
        }

        /// 灌一块音频并等它**走完全程**（与 [`Rig::feed`] 同一条围栏：先等命令被
        /// 消化掉，再等传输层静默，最后等处理计数涨）。
        fn feed(&self, samples: Vec<f32>) {
            let inbox = self
                .engine
                .workers
                .lock()
                .values()
                .next()
                .map(|handle| Arc::clone(&handle.inbox))
                .expect("得先起会话");
            self.wait_until(|| inbox.state.lock().notes.is_empty());
            self.wait_until(|| wire_is_quiet(&self.wire));
            let before = inbox.counters();
            self.mic.emit(samples);
            self.wait_until(|| {
                let (processed, dropped) = inbox.counters();
                processed + dropped > before.0 + before.1
            });
        }

        /// 门状态事件里最近一次报的"开没开"。
        fn gate_open(&self) -> Option<bool> {
            self.events
                .lock()
                .iter()
                .rev()
                .find_map(|event| match event {
                    Event::GateStatus { status, .. } => Some(status.active),
                    _ => None,
                })
        }
    }

    // --- 会话配置构造器（两个子模块的测试也用） ----------------------------

    pub(crate) fn speak_config() -> SessionConfig {
        SessionConfig {
            session_id: 1,
            pipeline: Pipeline::Speak,
            provider: crate::settings::ModelProvider::Aliyun,
            model_name: MODEL.to_string(),
            api_key: "sk-test".to_string(),
            target_language: "ja".to_string(),
            voice: Some("Tina".to_string()),
            voice_clone_frequency: None,
            gate: GateConfig::MANUAL,
            gate_active: false,
            input_device: None,
            output_device: Some("CABLE Input".to_string()),
            translate: true,
            monitor_translation: false,
            loopback_target: None,
            denoise: true,
            aec: true,
            source_language: None,
            aliyun_endpoint: crate::cloud::AliyunEndpoint::default(),
            network: crate::settings::NetworkSetting::default(),
        }
    }

    pub(crate) fn listen_config() -> SessionConfig {
        SessionConfig {
            session_id: 2,
            pipeline: Pipeline::Listen,
            provider: crate::settings::ModelProvider::Aliyun,
            model_name: MODEL.to_string(),
            api_key: "sk-test".to_string(),
            target_language: "zh".to_string(),
            voice: Some("Tina".to_string()),
            voice_clone_frequency: None,
            // 与运行时一致：听人说话不设电平门，无条件放行。
            gate: GateConfig::level(0.0),
            gate_active: true,
            input_device: None,
            output_device: None,
            translate: true,
            monitor_translation: false,
            loopback_target: Some(ListenTarget {
                executable: "Discord.exe".to_string(),
                display_name: "Discord".to_string(),
                include_process_tree: true,
            }),
            denoise: false,
            // 与运行时一致：听的那条腿没有回声路径。
            aec: false,
            source_language: None,
            aliyun_endpoint: crate::cloud::AliyunEndpoint::default(),
            network: crate::settings::NetworkSetting::default(),
        }
    }

    // --- 测试台 ------------------------------------------------------------

    /// 一整套装好的引擎 + 能观察的假件。
    pub(crate) struct Rig {
        pub(crate) engine: Arc<PipelineEngine>,
        pub(crate) runtime: Runtime,
        pub(crate) clock: Arc<TestClock>,
        pub(crate) wire: Arc<Wire>,
        pub(crate) mic: Arc<Mic>,
        pub(crate) speaker: Arc<Speaker>,
        pub(crate) dsp: Arc<Dsp>,
        pub(crate) events: Arc<Mutex<Vec<Event>>>,
    }

    impl Rig {
        fn new() -> Self {
            Self::with_rate(48_000)
        }

        pub(crate) fn with_rate(rate: u32) -> Self {
            Self::build(rate)
        }

        pub(crate) fn build(rate: u32) -> Self {
            Self::with_facts(rate, HostFacts::all_wired(HostKind::Windows))
        }

        /// 按给定的事实建夹具。现有 `Rig::build` 的行为逐字不变——它只是把
        /// `all_wired(Windows)` 这一份事实传进来（`HostFacts::all_wired` 是 `#[cfg(test)]`
        /// 的，所以这条构造子也只能在测试里用）。
        pub(crate) fn with_facts(rate: u32, facts: HostFacts) -> Self {
            let clock = Arc::new(TestClock::new());
            let runtime = Runtime::new(Settings::default(), Arc::clone(&clock) as Arc<dyn Clock>);
            // 外壳装配时会注入事实（`lib.rs` 第 13 步）；缺省那份是 fail-closed 的，
            // 不注入就等于"这台机器什么都没接上"。夹具里的 mic / 播放汇都接好了。
            runtime.set_host_facts(facts);
            runtime.set_secret_store(Arc::new(MemoryStore::default()));
            runtime.set_api_key("sk-test");

            let events = Arc::new(Mutex::new(Vec::new()));
            let sink = Arc::clone(&events);
            runtime.add_listener(Arc::new(move |event: &Event| {
                sink.lock().push(event.clone());
            }));

            let wire = Arc::new(Wire::default());
            let mic = Arc::new(Mic::new(rate));
            let speaker = Arc::new(Speaker::default());
            let dsp = Arc::new(Dsp::default());

            let deps = Deps {
                transport: {
                    let wire = Arc::clone(&wire);
                    Box::new(move || {
                        let inbox = wire.open_inbox();
                        Box::new(WireHandle(Arc::clone(&wire), inbox)) as Box<dyn Transport>
                    })
                },
                capture: {
                    let mic = Arc::clone(&mic);
                    Box::new(move || {
                        Box::new(MicHandle(Arc::clone(&mic))) as Box<dyn CaptureSource>
                    })
                },
                playback: {
                    let speaker = Arc::clone(&speaker);
                    Box::new(move || {
                        Box::new(SpeakerHandle(Arc::clone(&speaker))) as Box<dyn PlaybackSink>
                    })
                },
                denoise: {
                    let dsp = Arc::clone(&dsp);
                    Box::new(move || {
                        if dsp.fail.load(Ordering::SeqCst) {
                            return Err(PortError::new("降噪模型加载失败"));
                        }
                        Ok(Box::new(DenoiseHandle(Arc::clone(&dsp))) as Box<dyn Denoise>)
                    })
                },
                net_out: None,
                // 回声消除：夹具里给一台**直通 + 记账**的假件。`all_wired(Windows)` 这一档的
                // Speak 清单会装上 `Op::Aec`（`soft_aec` 位 + 缺省开的 `speak.aec`），
                // 直通件不改样本 ⇒ 既有 16 份金样的轨迹不受它影响；三格计数由 W5 新加的
                // 四条场景（`# aec` 段）读走。真实现见 `vox-dsp/src/aec.rs`。
                aec: {
                    let dsp = Arc::clone(&dsp);
                    Box::new(move |_rate| {
                        dsp.aec_builds.fetch_add(1, Ordering::SeqCst);
                        Ok(Box::new(AecHandle(Arc::clone(&dsp))) as Box<dyn Aec>)
                    })
                },
                // 48k → 16k 是三抽一，正好对上真实比例。
                resample: Box::new(|input, output| {
                    let step = (input / output).max(1) as usize;
                    Box::new(Decimate { step }) as Box<dyn Resample>
                }),
            };

            let engine = PipelineEngine::new(runtime.clone(), deps);
            runtime.set_control(Arc::clone(&engine) as Arc<dyn PipelineControl>);

            Self {
                engine,
                runtime,
                clock,
                wire,
                mic,
                speaker,
                dsp,
                events,
            }
        }

        /// 直接给引擎派一条 Start 并等它连上（采集开了就说明启动流程走完了）。
        ///
        /// 绕过账本，所以账本里的 `session_id` 还是 0，那边的 `on_*` 会挡住回调；
        /// 要观察账本状态的测试用 [`Rig::boot`]。
        pub(crate) fn start(&self, config: SessionConfig) -> u64 {
            let session_id = config.session_id;
            let connects = self.wire.connects.load(Ordering::SeqCst);
            self.engine
                .apply(PipelineCommand::Start(Box::new(config)))
                .expect("Start 不该失败");
            self.wait_until(|| {
                self.mic.target().is_some() && self.wire.connects.load(Ordering::SeqCst) > connects
            });
            session_id
        }

        /// 直通（关翻译）模式起会话：不连 WS，等采集 + 播放汇都开起来。
        pub(crate) fn start_passthrough(&self, config: SessionConfig) -> u64 {
            let session_id = config.session_id;
            self.engine
                .apply(PipelineCommand::Start(Box::new(config)))
                .expect("Start 不该失败");
            self.wait_until(|| {
                self.mic.target().is_some() && self.speaker.opens.load(Ordering::SeqCst) >= 1
            });
            session_id
        }

        /// 从账本这头开一条流水线（`Runtime::start` → 派命令 → 引擎起线程）。
        /// 账本会记住会话号，所以 `on_*` 回调都能落地。
        pub(crate) fn boot(&self, pipeline: Pipeline) -> u64 {
            self.runtime.start(pipeline);
            self.wait_until(|| self.mic.target().is_some());
            self.engine
                .workers
                .lock()
                .get(&pipeline)
                .map(|h| h.session_id)
                .expect("起完该有把手")
        }

        /// 自旋等条件成立。工作线程是真线程，得等它跑到。
        pub(crate) fn wait_until(&self, mut cond: impl FnMut() -> bool) {
            let deadline = std::time::Instant::now() + Duration::from_secs(5);
            while std::time::Instant::now() < deadline {
                if cond() {
                    return;
                }
                thread::sleep(Duration::from_millis(1));
            }
            panic!("等超时了");
        }

        /// 灌一块音频并等它**走完全程**——上行（这块音频被处理完）与下行（排给
        /// 这条会话的服务端消息被 `handle_message` 吃完）都盖住。
        ///
        /// 上行等的是"处理计数涨了"，不是"输入队列空了"——队列空只说明块被取走了，
        /// 处理可能还没跑完，那样断言会抢在结果前面。
        ///
        /// 下行必须**两步**才盖得住，少一步都是骰子：
        ///
        /// 1. 先等 `Wire` 的收件箱全空。只等处理计数的话，下行的路根本不在围栏里：
        ///    一拍的顺序是 `take_audio`（涨计数）**在前**、`drain_messages` 在后，
        ///    等计数的那一方可以在 drain 之前就返回，于是服务端那批消息
        ///    （`audio_delta` → `sink.push`、字幕、用量）整批还躺在收件箱里，
        ///    `snapshot_play` 就把轨迹定型了；`shutdown` 的停止旗一竖，剩下的
        ///    消息连 `handle_message` 都进不去。平时这个窗口是微秒级、几乎撞不上，
        ///    负载一起来就会被真撞上（48 个 `yes` 连跑：22 次里红 2 次，~9%；
        ///    签名一律是 `play pushed 0 cbf29ce484222325`——FNV-1a 空串，
        ///    播放汇一个样本都没收到）。
        /// 2. 收件箱空之后**再灌这块音频**、等计数涨。空是在 `recv` 弹出最后一条
        ///    那一刻出现的，弹出与处理之间还能被抢占；而这次计数上涨只能来自
        ///    "收件箱空之后的那一拍"，也就是那一拍的 `drain_messages` 一定跑完了。
        pub(crate) fn feed(&self, samples: Vec<f32>) {
            let inbox = self.inbox().expect("得先起会话");
            // 先等命令被消化掉再灌音频。
            //
            // 一拍里先 take_notes 再 take_audio，但要是工作线程**已经**走过了
            // take_notes 正在啃音频，刚投的命令就得等下一拍——这块音频会抢在
            // 命令生效前被处理掉。等到命令队列空了，说明它已经被取走并当场生效了。
            self.wait_until(|| inbox.state.lock().notes.is_empty());
            // 再等传输层静默（见上），然后才灌这块音频。
            self.wait_until(|| wire_is_quiet(&self.wire));
            let before = inbox.counters();
            self.mic.emit(samples);
            self.wait_until(|| {
                let (processed, dropped) = inbox.counters();
                processed + dropped > before.0 + before.1
            });
        }

        fn inbox(&self) -> Option<Arc<Inbox>> {
            self.engine
                .workers
                .lock()
                .values()
                .next()
                .map(|h| Arc::clone(&h.inbox))
        }

        /// 排一条服务端消息给**当下最后连上**的那条会话。
        ///
        /// 先等连接真的建起来：把手是 spawn 的那一刻就登记进表的，socket 是线程
        /// 自己跑到 `boot()` 才连的，中间这段窗口收件箱还不存在。
        pub(crate) fn push_message(&self, json: impl Into<String>) {
            self.await_connect();
            self.wire.push_message(json);
        }

        pub(crate) fn push_closed(&self) {
            self.await_connect();
            self.wire.push_closed();
        }

        /// 等到会话数追上工作线程数——每条活着的流水线都连上了。
        fn await_connect(&self) {
            let want = self.engine.workers.lock().len();
            self.wait_until(|| self.wire.inboxes.lock().len() >= want);
        }

        pub(crate) fn events(&self) -> Vec<Event> {
            self.events.lock().clone()
        }

        pub(crate) fn drain_events(&self) -> Vec<Event> {
            std::mem::take(&mut *self.events.lock())
        }

        /// 捞一条流水线最近一次 `LatencyChanged` 的快照（有的话）。
        fn latency_snapshot(&self, pipeline: Pipeline) -> Option<LatencySnapshot> {
            self.events.lock().iter().rev().find_map(|e| match e {
                Event::LatencyChanged {
                    pipeline: p,
                    latency,
                } if *p == pipeline => Some((**latency).clone()),
                _ => None,
            })
        }
    }

    // --- 启动 / 收尾 -------------------------------------------------------

    #[test]
    fn starting_a_session_connects_handshakes_and_opens_capture() {
        let rig = Rig::new();
        rig.start(speak_config());

        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 1);
        // 连上先发一次 session.update，不发的话服务端用默认配置，翻译语言是错的。
        let sent = rig.wire.sent();
        assert_eq!(sent.len(), 1, "启动只该发握手这一帧");
        assert!(sent[0].contains("session.update"));
        assert!(sent[0].contains("\"ja\""), "握手要带目标语言：{}", sent[0]);
        // 要出声的会话才开播放汇，设备跟着设置走。
        assert_eq!(
            rig.speaker.opened.lock().clone(),
            Some(Some("CABLE Input".to_string()))
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_booted_pipeline_reports_ready_to_the_ledger() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.engine.shutdown();
    }

    #[test]
    fn text_only_sessions_never_open_playback() {
        let rig = Rig::new();
        let mut config = listen_config();
        config.voice = None;
        rig.start(config);
        assert!(
            rig.speaker.opened.lock().is_none(),
            "纯文字听译不该开播放汇"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn stop_waits_until_the_session_actually_wraps_up() {
        let rig = Rig::new();
        let session = rig.start(speak_config());

        rig.engine
            .apply(PipelineCommand::Stop {
                session_id: session,
            })
            .expect("Stop 不该失败");

        // Stop 返回时线程必须已经收完尾：采集停了、socket 关了、把手也摘了。
        assert_eq!(rig.mic.stops.load(Ordering::SeqCst), 1, "采集该停了");
        assert!(rig.wire.closes.load(Ordering::SeqCst) >= 1, "socket 该关了");
        assert!(rig.engine.workers.lock().is_empty(), "把手该摘了");
    }

    #[test]
    fn a_stale_stop_does_not_kill_the_live_session() {
        let rig = Rig::new();
        rig.start(speak_config());
        // 会话号对不上：这是上一条会话的 Stop，忽略。
        rig.engine
            .apply(PipelineCommand::Stop { session_id: 999 })
            .expect("过期 Stop 也该被吃掉");
        assert_eq!(rig.mic.stops.load(Ordering::SeqCst), 0, "现役会话不该被停");
        rig.engine.shutdown();
    }

    #[test]
    fn restarting_the_same_pipeline_retires_the_old_worker() {
        let rig = Rig::new();
        rig.start(speak_config());
        let mut again = speak_config();
        again.session_id = 7;
        rig.start(again);

        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 2);
        // 两条会话共用一个假采集源，第一条被收尾时会调它的 stop()。
        assert!(rig.mic.stops.load(Ordering::SeqCst) >= 1, "旧会话该被收掉");
        assert_eq!(rig.engine.workers.lock().len(), 1, "一条流水线只留一个线程");
        rig.engine.shutdown();
    }

    // --- 音频链 ------------------------------------------------------------

    /// 一块 40 ms @ 48 kHz 的响音频。
    fn loud_block() -> Vec<f32> {
        vec![0.5; 1920]
    }

    /// 一块 40 ms @ 48 kHz 的静音。
    fn quiet_block() -> Vec<f32> {
        vec![0.0; 1920]
    }

    #[test]
    fn audio_flows_through_denoise_gate_resample_then_uploads() {
        let rig = Rig::new();
        let mut config = speak_config();
        // 手动门，一开始就开着闸。
        config.gate_active = true;
        rig.start(config);

        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() >= 1);

        // 降噪跑在阀门前面，所以哪怕闸最后放行，降噪也已经调过了。
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 1);
        assert_eq!(rig.wire.audio_frames(), 1, "开着闸的响音频该上传一帧");
        rig.engine.shutdown();
    }

    #[test]
    fn a_closed_manual_gate_uploads_nothing() {
        let rig = Rig::new();
        // gate_active = false：热键没按住。
        rig.start(speak_config());

        rig.feed(loud_block());
        rig.feed(loud_block());

        // 阀门照样看过这些样本（要出 RMS 给 UI），但一个字节都没上传。
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 2);
        assert_eq!(rig.wire.audio_frames(), 0, "闸关着不许上传");
        rig.engine.shutdown();
    }

    #[test]
    fn the_initial_gate_state_takes_effect_inside_the_worker_thread() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.gate_active = true;
        rig.start(config);

        // 没发过任何 SetGateActive，第一块音频就该放行——初始状态是在线程里
        // 同步生效的，不靠后续命令补（旧版的坑）。
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        rig.engine.shutdown();
    }

    #[test]
    fn listen_upload_is_unconditional_and_skips_denoise() {
        let rig = Rig::new();
        rig.start(listen_config());

        // 听人说话的电平门阈值是 0：静音也原样上传。
        // 环回抓的是对方程序的数字源，假底噪会骗电平门误判"正在说话"，
        // 与其烧 token 传垃圾，不如全放行（省 token 靠服务端 VAD）。
        rig.feed(quiet_block());
        assert_eq!(rig.wire.audio_frames(), 1, "门没有阈值，静音也该上传");
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        // 听人说话不降噪——数字源本来就干净。
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 0);
        rig.engine.shutdown();
    }

    #[test]
    fn denoise_is_skipped_when_the_capture_rate_is_not_48k() {
        // 降噪只在 48 kHz 有效，率对不上就跳过，别把信号搞坏。
        let rig = Rig::with_rate(44_100);
        let mut config = speak_config();
        config.gate_active = true;
        rig.start(config);

        rig.feed(vec![0.5; 1764]);
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 0);
        rig.engine.shutdown();
    }

    /// 降噪降级有**两支**，报得不一样：采集率对不上只记一句日志，工厂起不来
    /// 还要通知用户一句。差分台只抓 `Event` 流、抓不到 `tracing`
    /// （S4-B 稿 §9.3 的 O-4 / §11 M1），所以这条单测是那句通知在
    /// [`Worker::report_denoise_degrade`] 里的落点证明：两支都走到、且不串味。
    #[test]
    fn the_two_denoise_degrades_report_differently() {
        let noticed = |rig: &Rig| {
            rig.events().iter().any(|event| {
                matches!(event, Event::Notice { notice } if notice.msg.key == key::DENOISE_DISABLED)
            })
        };

        // 支路一：采集率 44.1 kHz ≠ `DENOISE_RATE`（`DenoiseSkip::Rate`）。
        let rig = Rig::with_rate(44_100);
        let mut config = speak_config();
        config.gate_active = true;
        rig.start(config);
        rig.feed(vec![0.5; 1764]);
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 0);
        assert!(
            !noticed(&rig),
            "采集率对不上只是这台机器的常态，不该拿它去打扰用户"
        );
        rig.engine.shutdown();

        // 支路二：48 kHz 但降噪器造不出来（`DenoiseSkip::Factory`）。
        let rig = Rig::new();
        rig.dsp.fail.store(true, Ordering::SeqCst);
        let mut config = speak_config();
        config.gate_active = true;
        rig.start(config);
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 0);
        assert!(noticed(&rig), "降噪器起不来要告诉用户这一轮没开降噪");
        rig.engine.shutdown();
    }

    // --- 直通（关翻译=输出原声） -------------------------------------------

    #[test]
    fn passthrough_sends_original_voice_to_the_output_device_without_connecting() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.translate = false;
        config.gate_active = true;
        rig.start_passthrough(config);

        // 直通不连云端：没有握手、没有传输。
        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 0, "直通不该连 WS");

        // 闸门开着，灌一块响音频 → 原声进播放汇，不上传。
        rig.feed(loud_block());
        rig.wait_until(|| !rig.speaker.played.lock().is_empty());
        let played = rig.speaker.played.lock().clone();
        assert!(!played.is_empty(), "原声该进输出设备");
        assert!(
            played.iter().all(|&s| (s - 0.5).abs() < 0.01),
            "播放的原声该是被推的整块值"
        );
        assert_eq!(rig.wire.audio_frames(), 0, "直通没有上传帧");
        rig.engine.shutdown();
    }

    #[test]
    fn passthrough_stays_silent_while_the_gate_is_closed() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.translate = false;
        // 闸门默认关着（热键没按）。
        rig.start_passthrough(config);

        rig.feed(loud_block());
        rig.feed(loud_block());

        assert!(
            rig.speaker.played.lock().is_empty(),
            "闸关着不许把原声送出去"
        );
        assert_eq!(rig.wire.audio_frames(), 0);
        rig.engine.shutdown();
    }

    // --- 队列：满了丢最旧的 ------------------------------------------------

    #[test]
    fn a_full_input_queue_drops_the_oldest_block() {
        let inbox = Inbox::default();
        let chunk = |tag: f32| AudioChunk {
            samples: vec![tag],
            sample_rate: 48_000,
            channels: 1,
        };
        // 灌满 8 格。
        for i in 0..INPUT_QUEUE_SIZE {
            inbox.push_audio(chunk(i as f32));
        }
        assert_eq!(inbox.dropped(), 0, "刚好装满不该丢");

        // 第 9 块进来，最旧的（0 号）被挤掉。
        inbox.push_audio(chunk(999.0));
        assert_eq!(inbox.dropped(), 1);
        assert_eq!(inbox.state.lock().audio.len(), INPUT_QUEUE_SIZE, "深度不变");
        let first = inbox.take_audio().expect("队列里该有货");
        assert_eq!(first.chunk.samples[0], 1.0, "掉的该是最旧的那块");
    }

    #[test]
    fn dropped_blocks_only_warn_on_the_first_and_every_25th() {
        // 警告频率是照抄旧版的：第 1 次、之后每 25 次。日志被刷爆比丢帧更难查问题。
        let should_warn = |dropped: u64| dropped == 1 || dropped.is_multiple_of(25);
        assert!(should_warn(1));
        assert!(!should_warn(2));
        assert!(!should_warn(24));
        assert!(should_warn(25));
        assert!(!should_warn(26));
        assert!(should_warn(50));
    }

    #[test]
    fn audio_that_arrives_after_stop_is_dropped_not_queued() {
        let inbox = Inbox::default();
        inbox.stop();
        inbox.push_audio(AudioChunk {
            samples: vec![0.5],
            sample_rate: 48_000,
            channels: 1,
        });
        assert!(inbox.state.lock().audio.is_empty(), "停了之后的音频直接丢");
    }

    // --- 序号闸 ------------------------------------------------------------

    #[test]
    fn a_stale_gate_command_is_discarded() {
        let rig = Rig::new();
        let session = rig.start(speak_config());

        // seq 5 开闸。
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: session,
                seq: 5,
                active: true,
            })
            .unwrap();
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        let after_open = rig.wire.audio_frames();

        // seq 3 关闸——比 5 旧，是被超车的过期命令，必须扔掉。
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: session,
                seq: 3,
                active: false,
            })
            .unwrap();
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() > after_open);
        assert!(
            rig.wire.audio_frames() > after_open,
            "过期的关闸命令不该真把闸关上"
        );

        // seq 6 关闸——比 5 新，认。
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: session,
                seq: 6,
                active: false,
            })
            .unwrap();
        // 闸关上后第一块会补一段静音尾（服务端靠它切段），之后就彻底没了。
        rig.feed(loud_block());
        let settled = rig.wire.audio_frames();
        rig.feed(loud_block());
        rig.feed(loud_block());
        assert_eq!(rig.wire.audio_frames(), settled, "新命令该真把闸关上");
        rig.engine.shutdown();
    }

    #[test]
    fn gate_commands_for_another_session_go_nowhere() {
        let rig = Rig::new();
        rig.start(speak_config());
        // 会话号对不上：这是别人的命令。
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: 998,
                seq: 1,
                active: true,
            })
            .unwrap();
        rig.feed(loud_block());
        assert_eq!(rig.wire.audio_frames(), 0, "别人的开闸命令不该开我的闸");
        rig.engine.shutdown();
    }

    // --- 阀门状态节流 ------------------------------------------------------

    /// 数一数账本发出的阀门状态事件。
    fn gate_events(events: &[Event]) -> usize {
        events
            .iter()
            .filter(|e| matches!(e, Event::GateStatus { .. }))
            .count()
    }

    #[test]
    fn gate_status_is_throttled_to_one_every_200ms() {
        let rig = Rig::new();
        // 默认激活方式是 Toggle，配的是电平门，静音/说话两个状态好摆。
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // 第一块静音：状态从"没报过"变成 Silence，报一次。
        rig.feed(quiet_block());
        assert_eq!(gate_events(&rig.events()), 1);

        // 时钟不动、状态不变的后续块：全被节流吃掉。25 Hz 的 RMS 会把 UI 刷爆。
        rig.drain_events();
        for _ in 0..5 {
            rig.feed(quiet_block());
        }
        assert_eq!(gate_events(&rig.events()), 0, "同状态又没到 200 ms，不许报");

        // 满 200 ms 了，哪怕状态没变也报一次（UI 要知道 RMS 还在动）。
        rig.clock.advance(GATE_THROTTLE_MS);
        rig.feed(quiet_block());
        assert_eq!(gate_events(&rig.events()), 1);
        rig.engine.shutdown();
    }

    #[test]
    fn a_state_change_reports_immediately_even_inside_the_throttle_window() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.feed(quiet_block());
        rig.drain_events();

        // 时钟一动不动，但状态从 Silence 变成 Speech：这是要紧事，立刻报。
        rig.feed(loud_block());
        assert_eq!(gate_events(&rig.events()), 1, "状态变了就得马上报");
        rig.engine.shutdown();
    }

    #[test]
    fn changing_the_gate_config_resets_the_throttle() {
        let rig = Rig::new();
        let session = rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.feed(quiet_block());
        rig.drain_events();

        // 换门：节流的两个记录都得清掉，不然新门的第一拍会被吞。
        rig.engine
            .apply(PipelineCommand::SetGateConfig {
                session_id: session,
                seq: 1,
                config: GateConfig::level(0.5),
            })
            .unwrap();
        rig.feed(quiet_block());
        assert_eq!(gate_events(&rig.events()), 1, "换门后第一拍必须报");
        rig.engine.shutdown();
    }

    // --- 服务端消息：字幕 / 用量 / 语音 ------------------------------------

    /// 攒一片文字增量。解码器自己往后拼，所以传的是**这一片**，不是整句。
    fn text_delta(piece: &str) -> String {
        format!(
            r#"{{"type":"response.text.delta","delta":{}}}"#,
            serde_json::to_string(piece).unwrap()
        )
    }

    /// 一句说完了，`text` 是服务端给的整句终稿。
    fn text_done(full: &str) -> String {
        format!(
            r#"{{"type":"response.text.done","text":{}}}"#,
            serde_json::to_string(full).unwrap()
        )
    }

    fn audio_delta(pcm: &[i16]) -> String {
        let mut bytes = Vec::new();
        for sample in pcm {
            bytes.extend_from_slice(&sample.to_le_bytes());
        }
        use base64::Engine as _;
        let b64 = base64::engine::general_purpose::STANDARD.encode(&bytes);
        format!(r#"{{"type":"response.audio.delta","delta":"{b64}"}}"#)
    }

    fn speech_started(audio_start_ms: u64) -> String {
        format!(
            r#"{{"type":"input_audio_buffer.speech_started","audio_start_ms":{audio_start_ms},"item_id":"item-a"}}"#
        )
    }

    /// 只挑字幕事件里的增量文本。
    fn subtitle_deltas(events: &[Event]) -> Vec<String> {
        events
            .iter()
            .filter_map(|e| match e {
                Event::SubtitleDelta { text, .. } => Some(text.clone()),
                _ => None,
            })
            .collect()
    }

    #[test]
    fn cumulative_text_deltas_are_diffed_into_suffixes() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // 服务端发的是整句，字幕轨是往后追加的，所以只该看见后缀。
        // 协议层每片都吐"到目前为止的整句"，流水线得自己减掉发过的部分。
        rig.push_message(text_delta("こんに"));
        rig.push_message(text_delta("ちは"));
        rig.wait_until(|| subtitle_deltas(&rig.events()).len() >= 2);

        assert_eq!(subtitle_deltas(&rig.events()), vec!["こんに", "ちは"]);
        rig.engine.shutdown();
    }

    #[test]
    fn a_rewritten_sentence_falls_back_to_the_whole_text() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        rig.push_message(text_delta("こんに"));
        // 服务端把整句改译了（`done` 里的终稿不以发过的开头）：整句重发，
        // 别硬算差集算出一串乱码。
        rig.push_message(text_done("さようなら"));
        rig.wait_until(|| subtitle_deltas(&rig.events()).len() >= 2);

        assert_eq!(subtitle_deltas(&rig.events()), vec!["こんに", "さようなら"]);
        rig.engine.shutdown();
    }

    /// 回归：一轮只发 `response.done`、不发 `.text.done` 时，那句话也必须定稿。
    ///
    /// 不定稿的后果两半：字幕轨丢不掉非定稿句（`trim_sealed` 只丢定稿句 ⇒ 越叠越长），
    /// 以及 VRChat ChatBox 收不到终稿、长度基线跨轮残留（下一句短话会被 +6 压住）。
    #[test]
    fn a_turn_that_ends_without_text_done_still_seals_the_sentence() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // LiveTranslate 形状：整句还在 stash 里，然后一轮结束——没有 `.text.done`。
        rig.push_message(r#"{"type":"response.text.text","text":"","stash":"你好吗"}"#);
        rig.push_message(r#"{"type":"response.done"}"#);
        rig.wait_until(|| {
            rig.events()
                .iter()
                .any(|event| matches!(event, Event::SubtitleDelta { done: true, .. }))
        });

        let sealed: Vec<Option<String>> = rig
            .events()
            .iter()
            .filter_map(|event| match event {
                Event::SubtitleDelta {
                    done: true,
                    confirmed,
                    ..
                } => Some(confirmed.clone()),
                _ => None,
            })
            .collect();
        assert_eq!(
            sealed,
            vec![Some("你好吗".to_string())],
            "该补且只补一条终稿，正文是整句（含 stash 里的尾巴）"
        );
        assert!(
            !rig.runtime.subtitle_frame().lines.is_empty(),
            "收口不能把已经显示的那句话抹掉"
        );
        rig.engine.shutdown();
    }

    /// 对照：`.text.done` 正常到位时，不允许再补第二条终稿（VRChat 会多一条一样的气泡）。
    #[test]
    fn a_normal_text_done_is_not_duplicated_by_the_turn_end() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        rig.push_message(r#"{"type":"response.text.text","text":"","stash":"你好吗"}"#);
        rig.push_message(r#"{"type":"response.text.done","text":"你好吗"}"#);
        // 带上 usage，好拿 `UsageChanged` 当「`response.done` 已经吃进去了」的同步点。
        rig.push_message(
            r#"{"type":"response.done","response":{"usage":{"input_tokens":30,"output_tokens":12,"total_tokens":42}}}"#,
        );
        rig.wait_until(|| {
            rig.events()
                .iter()
                .filter(|event| matches!(event, Event::SubtitleDelta { done: true, .. }))
                .count()
                >= 1
        });
        // 让 `response.done` 确实被吃进去，再数一遍。
        rig.wait_until(|| {
            rig.events()
                .iter()
                .any(|event| matches!(event, Event::UsageChanged { .. }))
        });
        let sealed = rig
            .events()
            .iter()
            .filter(|event| matches!(event, Event::SubtitleDelta { done: true, .. }))
            .count();
        assert_eq!(sealed, 1, "正常路径只能有一条终稿，实际 {sealed} 条");
        rig.engine.shutdown();
    }

    #[test]
    fn synthesized_voice_lands_in_the_playback_sink() {
        let rig = Rig::new();
        rig.start(speak_config());

        rig.push_message(audio_delta(&[16384i16, -16384]));
        rig.wait_until(|| rig.speaker.played.lock().len() >= 2);

        let played = rig.speaker.played.lock().clone();
        assert!(
            (played[0] - 0.5).abs() < 0.01,
            "PCM16 该按 32768 归一：{played:?}"
        );
        assert!((played[1] + 0.5).abs() < 0.01);
        rig.engine.shutdown();
    }

    /// F5：**产品路径上唯一那行接线**——`AudioDelta` 臂里
    /// `self.chain.push_playback_reference(&samples);`——的两条约定：
    /// ① AEC 节收到的参考就是 `pcm16_to_float(&pcm)` 那一段；② 它**早于** `sink.push`。
    ///
    /// 走**真路径**（不是直接调 chain）：照**设置 + 事实**推一份清单（`Op::Aec` 由
    /// `speak::composition` 自己装，W5 之后没有手插这一格的地方了）→
    /// `Worker::new` + `boot()` → 从**传输层**灌一条 `AudioDelta` → `drain_messages`
    /// （= `Worker::handle_server_event` 那条路）。
    ///
    /// 两条断言都靠**记录桩**（假 AEC 与假播放汇共用一份序号表）：AEC 收到参考时领一个
    /// 号、播放汇被 push 时领一个号，比大小就是比先后。样本那一条不用锁：假 AEC 记
    /// 「长度 + int16 量纲的整数校验和」，测试自己按同一条公式算一遍 `pcm16_to_float`。
    #[test]
    fn the_playback_reference_reaches_the_aec_stage_before_the_sink() {
        /// 共用的事件表。**只用原子量**，省掉一把锁。
        #[derive(Default)]
        struct RefLog {
            next: AtomicU64,
            /// AEC 节收到参考的序号 / 样本数 / int16 量纲校验和。
            aec_at: AtomicU64,
            aec_len: AtomicU64,
            aec_sum: std::sync::atomic::AtomicI64,
            /// 播放汇被 `push` 的序号。
            sink_at: AtomicU64,
        }

        impl RefLog {
            fn new() -> Self {
                Self {
                    aec_at: AtomicU64::new(u64::MAX),
                    sink_at: AtomicU64::new(u64::MAX),
                    ..Self::default()
                }
            }

            /// 领一个序号（谁先动手谁拿到小号）。
            fn stamp(&self) -> u64 {
                self.next.fetch_add(1, Ordering::SeqCst)
            }
        }

        /// 假回声消除：记下"收到参考"这件事与那一段样本，本身直通。
        struct LogAec(Arc<RefLog>);

        impl Aec for LogAec {
            fn process(&mut self, capture: &[f32]) -> Vec<f32> {
                capture.to_vec()
            }

            fn push_reference(&mut self, samples: &[f32]) {
                let at = self.0.stamp();
                let sum: i64 = samples.iter().map(|x| (x * 32768.0).round() as i64).sum();
                self.0.aec_at.store(at, Ordering::SeqCst);
                self.0.aec_len.store(samples.len() as u64, Ordering::SeqCst);
                self.0.aec_sum.store(sum, Ordering::SeqCst);
            }

            fn reset(&mut self) {}
        }

        /// 假播放汇：记下"被 push"这件事。
        struct LogSink(Arc<RefLog>);

        impl PlaybackSink for LogSink {
            fn open(&mut self, _device: Option<&str>, _source_rate: u32) -> PortResult<u32> {
                Ok(48_000)
            }

            fn push(&mut self, _samples: &[f32]) {
                let at = self.0.stamp();
                self.0.sink_at.store(at, Ordering::SeqCst);
            }

            fn flush(&mut self) {}
            fn close(&mut self) {}
        }

        let log = Arc::new(RefLog::new());
        let clock = Arc::new(TestClock::new());
        let runtime = Runtime::new(Settings::default(), Arc::clone(&clock) as Arc<dyn Clock>);
        runtime.set_host_facts(HostFacts::all_wired(HostKind::Windows));
        runtime.set_secret_store(Arc::new(MemoryStore::default()));
        runtime.set_api_key("sk-test");

        let wire = Arc::new(Wire::default());
        let mic = Arc::new(Mic::new(48_000));
        let dsp = Arc::new(Dsp::default());
        let deps = Deps {
            transport: {
                let wire = Arc::clone(&wire);
                Box::new(move || {
                    let inbox = wire.open_inbox();
                    Box::new(WireHandle(Arc::clone(&wire), inbox)) as Box<dyn Transport>
                })
            },
            capture: {
                let mic = Arc::clone(&mic);
                Box::new(move || Box::new(MicHandle(Arc::clone(&mic))) as Box<dyn CaptureSource>)
            },
            playback: {
                let log = Arc::clone(&log);
                Box::new(move || Box::new(LogSink(Arc::clone(&log))) as Box<dyn PlaybackSink>)
            },
            net_out: None,
            denoise: {
                let dsp = Arc::clone(&dsp);
                Box::new(move || Ok(Box::new(DenoiseHandle(Arc::clone(&dsp))) as Box<dyn Denoise>))
            },
            aec: {
                let log = Arc::clone(&log);
                Box::new(move |_rate| Ok(Box::new(LogAec(Arc::clone(&log))) as Box<dyn Aec>))
            },
            resample: Box::new(|input, output| {
                Box::new(Decimate {
                    step: (input / output).max(1) as usize,
                }) as Box<dyn Resample>
            }),
        };

        let config = speak_config();
        // 清单从**设置 + 事实**推出来（不手插那一格）：装不装 `Op::Aec` 是
        // `speak::composition` 的判据（`config.aec` + `soft_aec` 位），这一条要验的
        // 正是真路径上装上了它、而且是 `OP_ORDER` 里的第 3 格。
        let composition =
            Composition::of(&config, &HostFacts::all_wired(HostKind::Windows)).unwrap();
        assert_eq!(
            composition.ops.iter().map(Op::kind).collect::<Vec<_>>(),
            vec!["mono", "denoise", "aec", "gate", "resample"],
            "参考信号只有装了 `Op::Aec` 才有去处"
        );
        let plan = Plan::from(&composition).expect("清单该派得出作业单");

        let inbox = Arc::new(Inbox::default());
        let mut worker = Worker::new(runtime, Arc::new(deps), inbox, config, plan);
        worker.boot().expect("这一档该能建起来");

        // 灌一条 AudioDelta（走传输层 → `drain_messages` → `handle_server_event`）。
        let pcm: Vec<i16> = (0..480).map(|i| ((i * 37) % 2000) as i16 - 1000).collect();
        wire.push_message(audio_delta(&pcm));
        assert!(worker.drain_messages(0), "这一拍该收到那条消息");

        let aec_at = log.aec_at.load(Ordering::SeqCst);
        let sink_at = log.sink_at.load(Ordering::SeqCst);
        assert_ne!(
            aec_at,
            u64::MAX,
            "AEC 节必须收到参考——`AudioDelta` 那一行接线就是它唯一的来源"
        );
        assert_ne!(sink_at, u64::MAX, "播放汇该收到这段译音");
        assert!(
            aec_at < sink_at,
            "参考必须在 `sink.push` **之前**送（§5.1）：aec={aec_at} sink={sink_at}"
        );

        // ① 送的就是 `pcm16_to_float(&pcm)` 那一段：长度 + int16 量纲校验和都要对。
        let bytes: Vec<u8> = pcm.iter().flat_map(|v| v.to_le_bytes()).collect();
        let samples = pcm16_to_float(&bytes);
        assert_eq!(log.aec_len.load(Ordering::SeqCst) as usize, samples.len());
        let want: i64 = samples.iter().map(|x| (x * 32768.0).round() as i64).sum();
        assert_eq!(
            log.aec_sum.load(Ordering::SeqCst),
            want,
            "送进 AEC 的参考必须逐样本等于 `pcm16_to_float(&pcm)`"
        );
    }

    /// F5 的另一半：参考信号只喂给**主出口**那一段译音，回听那一路（`monitor_sink`）
    /// **不抄**（`chain.rs` 模块头那条约定、`AudioDelta` 分支的注释）。
    ///
    /// 理由：回听是给本人戴耳机听的，它的输出不进本机麦克风 ⇒ 不构成回声路径。
    /// 把它的样本也塞进参考，等于往参考里掺一段"其实没被播出去"的假回声。
    ///
    /// 断言靠**件数**说话（两条播放汇都是 `deps.playback` 造的，`boot` 里主出口先开、
    /// 回听后开）：一条 `AudioDelta` ⇒ 两条汇**各** `push` 一次、AEC 节**恰好**收到
    /// 一段参考。谁把 `push_playback_reference` 挪进（或复制到）回听那一支，第三个
    /// 计数就变 2。
    #[test]
    fn the_playback_reference_goes_to_the_primary_sink_only() {
        /// 开过哪一条播放汇。
        #[derive(Clone, Copy)]
        enum Which {
            Primary,
            Monitor,
        }

        /// 两条播放汇 + AEC 节共用的一份账。**只用原子量**。
        #[derive(Default)]
        struct Bill {
            /// `deps.playback` 被叫到过几次（= 开过几条播放汇）。
            sinks: AtomicU64,
            primary_pushes: AtomicU64,
            monitor_pushes: AtomicU64,
            /// AEC 节收到过几段参考。
            references: AtomicU64,
        }

        /// 假播放汇：只记"哪一条被 push 了"。
        struct BillSink {
            bill: Arc<Bill>,
            which: Which,
        }

        impl PlaybackSink for BillSink {
            fn open(&mut self, _device: Option<&str>, _source_rate: u32) -> PortResult<u32> {
                Ok(48_000)
            }

            fn push(&mut self, _samples: &[f32]) {
                let counter = match self.which {
                    Which::Primary => &self.bill.primary_pushes,
                    Which::Monitor => &self.bill.monitor_pushes,
                };
                counter.fetch_add(1, Ordering::SeqCst);
            }

            fn flush(&mut self) {}
            fn close(&mut self) {}
        }

        /// 假回声消除：只数参考来了几段。
        struct BillAec(Arc<Bill>);

        impl Aec for BillAec {
            fn process(&mut self, capture: &[f32]) -> Vec<f32> {
                capture.to_vec()
            }
            fn push_reference(&mut self, _samples: &[f32]) {
                self.0.references.fetch_add(1, Ordering::SeqCst);
            }
            fn reset(&mut self) {}
        }

        let bill = Arc::new(Bill::default());
        let clock = Arc::new(TestClock::new());
        let runtime = Runtime::new(Settings::default(), Arc::clone(&clock) as Arc<dyn Clock>);
        runtime.set_host_facts(HostFacts::all_wired(HostKind::Windows));
        runtime.set_secret_store(Arc::new(MemoryStore::default()));
        runtime.set_api_key("sk-test");

        let wire = Arc::new(Wire::default());
        let mic = Arc::new(Mic::new(48_000));
        let dsp = Arc::new(Dsp::default());
        let deps = Deps {
            transport: {
                let wire = Arc::clone(&wire);
                Box::new(move || {
                    let inbox = wire.open_inbox();
                    Box::new(WireHandle(Arc::clone(&wire), inbox)) as Box<dyn Transport>
                })
            },
            capture: {
                let mic = Arc::clone(&mic);
                Box::new(move || Box::new(MicHandle(Arc::clone(&mic))) as Box<dyn CaptureSource>)
            },
            playback: {
                let bill = Arc::clone(&bill);
                Box::new(move || {
                    // 主出口先在 `boot` 里开，回听随后由 `set_monitor_translation` 开。
                    let which = match bill.sinks.fetch_add(1, Ordering::SeqCst) {
                        0 => Which::Primary,
                        _ => Which::Monitor,
                    };
                    Box::new(BillSink {
                        bill: Arc::clone(&bill),
                        which,
                    }) as Box<dyn PlaybackSink>
                })
            },
            denoise: {
                let dsp = Arc::clone(&dsp);
                Box::new(move || Ok(Box::new(DenoiseHandle(Arc::clone(&dsp))) as Box<dyn Denoise>))
            },
            aec: {
                let bill = Arc::clone(&bill);
                Box::new(move |_rate| Ok(Box::new(BillAec(Arc::clone(&bill))) as Box<dyn Aec>))
            },
            net_out: None,
            resample: Box::new(|input, output| {
                Box::new(Decimate {
                    step: (input / output).max(1) as usize,
                }) as Box<dyn Resample>
            }),
        };

        // 回听开着 ⇒ 清单里两条播放汇，`monitor_sink` 在 `boot` 里建起来。
        let mut config = speak_config();
        config.monitor_translation = true;
        let composition =
            Composition::of(&config, &HostFacts::all_wired(HostKind::Windows)).unwrap();
        let plan = Plan::from(&composition).expect("清单该派得出作业单");

        let inbox = Arc::new(Inbox::default());
        let mut worker = Worker::new(runtime, Arc::new(deps), inbox, config, plan);
        worker.boot().expect("这一档该能建起来");
        assert_eq!(
            bill.sinks.load(Ordering::SeqCst),
            2,
            "主出口与回听各开一条播放汇"
        );

        let pcm: Vec<i16> = (0..480).map(|i| ((i * 37) % 2000) as i16 - 1000).collect();
        wire.push_message(audio_delta(&pcm));
        assert!(worker.drain_messages(0), "这一拍该收到那条消息");

        assert_eq!(
            bill.primary_pushes.load(Ordering::SeqCst),
            1,
            "主出口该收到这段译音"
        );
        assert_eq!(
            bill.monitor_pushes.load(Ordering::SeqCst),
            1,
            "回听照旧出声（这一条不是它的开关）"
        );
        assert_eq!(
            bill.references.load(Ordering::SeqCst),
            1,
            "参考只送一段：回听那一路的输出不进麦克风，不算回声路径"
        );
    }

    #[test]
    fn translation_audio_can_be_enabled_and_disabled_without_reconnecting() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.model_name = HOT_MODEL.to_string();
        config.voice = None;
        let output_device = config.output_device.clone();
        let session = rig.start(config);
        assert_eq!(rig.speaker.opens.load(Ordering::SeqCst), 0);

        rig.engine
            .apply(PipelineCommand::SetTranslationAudio {
                session_id: session,
                voice: Some("Tina".to_string()),
                output_device: output_device.clone(),
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.opens.load(Ordering::SeqCst) == 1);
        rig.wait_until(|| rig.wire.sent().len() >= 2);
        let enabled = rig.wire.sent();
        assert!(enabled
            .last()
            .unwrap()
            .contains(r#""modalities":["text","audio"]"#));
        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 1);

        rig.engine
            .apply(PipelineCommand::SetTranslationAudio {
                session_id: session,
                voice: None,
                output_device,
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.closes.load(Ordering::SeqCst) == 1);
        rig.wait_until(|| rig.wire.sent().len() >= 3);
        let disabled = rig.wire.sent();
        assert!(disabled
            .last()
            .unwrap()
            .contains(r#""modalities":["text"]"#));
        assert_eq!(
            rig.wire.connects.load(Ordering::SeqCst),
            1,
            "切换 TTS 不该重连"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn latency_keeps_server_vad_as_the_frontend_subtraction_baseline() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // 本地检测到语音的时刻是 0；120ms 后服务端确认 speech_started。
        rig.feed(loud_block());
        rig.clock.advance(120);
        rig.push_message(speech_started(0));
        rig.wait_until(|| {
            rig.latency_snapshot(Pipeline::Speak)
                .and_then(|latency| latency.server_vad.last_ms)
                == Some(120)
        });

        // 首字累计值仍以原始语音起点计；前端减去 server_vad 后得到 380ms。
        rig.clock.advance(380);
        rig.push_message(text_delta("訳"));
        rig.wait_until(|| {
            rig.latency_snapshot(Pipeline::Speak)
                .and_then(|latency| latency.first_text.last_ms)
                == Some(500)
        });
        let latency = rig.latency_snapshot(Pipeline::Speak).unwrap();
        assert_eq!(
            latency.first_text.last_ms.unwrap() - latency.server_vad.last_ms.unwrap(),
            380
        );
        rig.engine.shutdown();
    }

    /// 重连之后，服务端的 `audio_start_ms` 要按**新会话的时间线从 0 映**。
    /// 连接掉的那一刻，旧的 input buffer——连同它的时间线跨度——一起没了：
    /// 不清的话，新会话报的偏移 0 会映回"开机那一刻"的采集墙钟，把本轮
    /// 起点与 server_vad / first_text 全算虚。这条钉死的修法：
    /// 重连成功处清上传时间线 + turn 探针 + 兜底起点（`reconnect_inner`）。
    #[test]
    fn after_a_reconnect_the_server_timeline_maps_from_zero() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // 老连接里灌过一块：时间线上有一段"开机那一刻"的跨度，
        // 本地门也在那一刻开了探针。然后干等 4 秒（什么都不说）。
        rig.feed(loud_block());
        rig.clock.advance(4_000);

        // 对端跑了，重连接回来——服务端是新会话，input buffer 一片空白。
        rig.push_closed();
        rig.wait_until(|| rig.wire.connects.load(Ordering::SeqCst) >= 2);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.wait_until(|| wire_is_quiet(&rig.wire));
        rig.drain_events();

        // 新会话服务端 VAD 从 0 报：修前它映回开机那一刻 → server_vad ≈ 4000。
        rig.push_message(speech_started(0));
        rig.wait_until(|| {
            rig.latency_snapshot(Pipeline::Speak)
                .and_then(|latency| latency.server_vad.last_ms)
                .is_some()
        });
        let latency = rig.latency_snapshot(Pipeline::Speak).unwrap();
        assert_eq!(
            latency.server_vad.last_ms,
            Some(0),
            "新会话偏移 0 途中没有任何本地语音，轮次起点该是现在而不是 4 秒前"
        );

        // 同一轮的首字也按新起点走。
        rig.clock.advance(380);
        rig.push_message(text_delta("訳"));
        rig.wait_until(|| {
            rig.latency_snapshot(Pipeline::Speak)
                .and_then(|latency| latency.first_text.last_ms)
                .is_some()
        });
        assert_eq!(
            rig.latency_snapshot(Pipeline::Speak)
                .unwrap()
                .first_text
                .last_ms,
            Some(380)
        );
        rig.engine.shutdown();
    }

    /// `session.ready` 是冷启动数：后续 `session.updated`（重连、热更新都会带）
    /// 不许覆盖它，不然"过了 1 小时改一句语言"会把面板上的就绪时长算成 1 小时。
    #[test]
    fn session_ready_keeps_the_cold_start_value_across_later_session_updates() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        // 第一次回报就绪（服务端在握手后必发的那条）。
        rig.push_message(r#"{"type":"session.updated","session":{}}"#);
        rig.wait_until(|| {
            rig.latency_snapshot(Pipeline::Speak)
                .and_then(|latency| latency.session_ready_ms)
                .is_some()
        });
        let cold_ready = rig
            .latency_snapshot(Pipeline::Speak)
            .unwrap()
            .session_ready_ms
            .unwrap();
        rig.drain_events();

        // 一小时后随口一次热更新会再等来一个 session.updated：就绪时长不许动。
        // （快照值没变 → 账本的 dedup 不会再发事件，所以读账本槽位，不走事件流。）
        rig.clock.advance(3_600_000);
        rig.push_message(r#"{"type":"session.updated","session":{}}"#);
        // 等这条消息真被处理完（收件箱清空 = 下行排空），再读账本里的实际值。
        rig.wait_until(|| wire_is_quiet(&rig.wire));
        let latency = rig.runtime.snapshot().speak.latency;
        assert_eq!(
            latency.session_ready_ms,
            Some(cold_ready),
            "冷启动就绪只记第一份"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn headphone_monitor_can_be_toggled_without_reconnecting() {
        let rig = Rig::new();
        let session = rig.start(speak_config());
        assert_eq!(rig.speaker.opens.load(Ordering::SeqCst), 1);

        rig.engine
            .apply(PipelineCommand::SetMonitorTranslation {
                session_id: session,
                enabled: true,
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.opens.load(Ordering::SeqCst) == 2);
        assert_eq!(
            rig.wire.connects.load(Ordering::SeqCst),
            1,
            "回听不该重连云端"
        );

        rig.push_message(audio_delta(&[16384i16, -16384]));
        rig.wait_until(|| rig.speaker.played.lock().len() >= 4);
        assert_eq!(
            rig.speaker.played.lock().len(),
            4,
            "主输出和回听应各收到一份"
        );

        rig.engine
            .apply(PipelineCommand::SetMonitorTranslation {
                session_id: session,
                enabled: false,
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.closes.load(Ordering::SeqCst) >= 1);
        rig.speaker.played.lock().clear();
        rig.push_message(audio_delta(&[8192i16, -8192]));
        rig.wait_until(|| rig.speaker.played.lock().len() >= 2);
        assert_eq!(rig.speaker.played.lock().len(), 2, "关闭后只保留主输出");
        rig.engine.shutdown();
    }

    #[test]
    fn monitor_does_not_duplicate_an_already_default_primary_output() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.output_device = None;
        config.monitor_translation = true;
        rig.start(config);

        assert_eq!(
            rig.speaker.opens.load(Ordering::SeqCst),
            1,
            "主输出已经是系统默认时不能再开一路造成重音"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn every_finished_turn_is_recorded_into_usage() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);

        rig.push_message(
            r#"{"type":"response.done","response":{"usage":{"input_tokens":100,"output_tokens":40}}}"#,
        );
        rig.wait_until(|| !rig.runtime.usage().models.is_empty());

        // 记在**这条会话用的模型**名下，不是记一笔糊涂账。
        let model = rig
            .runtime
            .usage()
            .models
            .get(MODEL)
            .cloned()
            .expect("该有这个模型");
        assert_eq!(model.total.turns, 1, "每个 response.done 记一轮");
        assert_eq!(model.total.input_tokens, 100);
        assert_eq!(model.total.output_tokens, 40);
        assert_eq!(model.total.total_tokens, 140, "服务端没给总数就自己加");
        rig.engine.shutdown();
    }

    // --- 热更新 ------------------------------------------------------------

    #[test]
    fn hot_update_sends_a_session_update_without_reconnecting() {
        let rig = Rig::new();
        let mut config = speak_config();
        config.model_name = HOT_MODEL.to_string();
        let session = rig.start(config);

        rig.engine
            .apply(PipelineCommand::HotUpdate {
                session_id: session,
                target_language: Some("en".to_string()),
                voice: Some("Cherry".to_string()),
            })
            .unwrap();
        rig.wait_until(|| rig.wire.sent().len() >= 2);

        let sent = rig.wire.sent();
        assert!(sent[1].contains("session.update"));
        assert!(sent[1].contains("\"en\""), "得带新语言：{}", sent[1]);
        assert!(sent[1].contains("Cherry"), "得带新音色：{}", sent[1]);
        // 换语言不重连——重连要几百毫秒，说话就断了。
        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 1);
        assert_eq!(rig.wire.closes.load(Ordering::SeqCst), 0);
        rig.engine.shutdown();
    }

    #[test]
    fn qwen38_language_change_reconnects_quietly_instead_of_session_update() {
        // qwen3.8 会拒中途 session.update（session already started）：改成
        // 静默重连，让新握手带新参数。
        let rig = Rig::new();
        let session = rig.start(speak_config());
        rig.drain_events();

        rig.engine
            .apply(PipelineCommand::HotUpdate {
                session_id: session,
                target_language: Some("en".to_string()),
                voice: None,
            })
            .unwrap();
        rig.wait_until(|| rig.wire.connects.load(Ordering::SeqCst) >= 2);
        rig.wait_until(|| rig.wire.sent().len() >= 2);

        let sent = rig.wire.sent();
        assert_eq!(sent.len(), 2, "只有两次握手，没有中途帧：{sent:?}");
        assert!(sent[1].contains("session.update") && sent[1].contains("\"en\""));
        assert_eq!(rig.wire.closes.load(Ordering::SeqCst), 1, "旧连接收掉了");
        assert!(
            rig.events()
                .iter()
                .all(|e| !matches!(e, Event::Notice { .. })),
            "有意重连不弹通知：{:?}",
            rig.events()
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_deliberate_reconnect_holds_a_few_seconds_of_audio() {
        let inbox = Inbox::default();
        let chunk = || AudioChunk {
            samples: vec![0.0],
            sample_rate: 48_000,
            channels: 1,
        };
        inbox.set_holding(true);
        for _ in 0..HOLD_QUEUE_SIZE {
            inbox.push_audio(chunk());
        }
        assert_eq!(inbox.dropped(), 0, "3 秒内不丢");
        inbox.push_audio(chunk());
        assert_eq!(inbox.dropped(), 1, "超了照旧丢最旧的");
        assert_eq!(inbox.state.lock().audio.len(), HOLD_QUEUE_SIZE);
    }

    #[test]
    fn listen_ignores_hot_update() {
        // 听人说话的目标语言固定中文，热更新对它没有意义。
        let rig = Rig::new();
        let session = rig.start(listen_config());
        rig.engine
            .apply(PipelineCommand::HotUpdate {
                session_id: session,
                target_language: Some("en".to_string()),
                voice: None,
            })
            .unwrap();
        // 听人说话是电平门阈值 0，静音也上传；拿一拍当围栏，确保通知已被消化过。
        rig.feed(quiet_block());
        rig.wait_until(|| rig.wire.sent().len() >= 2);
        // 除了启动握手那一次 session.update，热更新不许再发第二个。
        let updates = rig
            .wire
            .sent()
            .iter()
            .filter(|f| f.contains("session.update"))
            .count();
        assert_eq!(
            updates, 1,
            "听人说话不响应热更新，不该有第二帧 session.update"
        );
        assert!(
            rig.wire.sent().iter().all(|f| !f.contains("\"en\"")),
            "别把新语言热进去：{:?}",
            rig.wire.sent()
        );
        rig.engine.shutdown();
    }

    #[test]
    fn an_empty_hot_update_sends_nothing() {
        let rig = Rig::new();
        let session = rig.start(speak_config());
        rig.engine
            .apply(PipelineCommand::HotUpdate {
                session_id: session,
                target_language: None,
                voice: None,
            })
            .unwrap();
        rig.feed(quiet_block());
        assert_eq!(rig.wire.sent().len(), 1, "什么都没改就别发帧");
        rig.engine.shutdown();
    }

    /// **INV-1：任何 `Note` 都不许重建算子链。**
    ///
    /// 重建 = 丢降噪的 480 帧缓冲与 RNNoise 内部状态、丢重采样的输入缓冲，
    /// 上行时间线上凭空少一段/多一段，而且**降噪的首帧丢弃会再来一次**
    /// （`denoise.rs` 满帧才出货、首帧扔掉）。改语言 / 换音色 / 换门 / 换播放
    /// 设备全是下行与控制面的事，碰不到上行链。
    ///
    /// 怎么验：降噪与重采样两个工厂**各只被叫一次**，而且真正吃过音频的实例
    /// 始终只有第 0 号。每派一条 `Note` 都得顺带验它**真的生效了**（发帧 / 开
    /// 关播放汇 / 门开合），否则"通知全被丢掉"也会让这条用例绿。
    #[test]
    fn no_note_rebuilds_the_chain() {
        let rig = ProbeRig::new();
        let session = rig.start();
        assert_eq!(
            rig.builds.denoise.load(Ordering::SeqCst),
            1,
            "建链时造一个降噪器"
        );
        assert_eq!(
            rig.builds.resample.load(Ordering::SeqCst),
            1,
            "建链时造一个重采样器"
        );

        // 门关着：链照跑（降噪吃到这一块），但一块也不上传，所以重采样还没东西吃。
        rig.feed(loud_block());
        assert_eq!(rig.builds.denoise_seen.lock().len(), 1, "降噪吃到过音频");
        assert!(
            rig.builds.resample_seen.lock().is_empty(),
            "门关着，门后头的重采样还没东西吃"
        );
        assert_eq!(rig.wire.audio_frames(), 0, "门关着不该上传");

        // ① 热更新换语言：下行发帧，链一动不动。
        rig.engine
            .apply(PipelineCommand::HotUpdate {
                session_id: session,
                target_language: Some("en".to_string()),
                voice: None,
            })
            .unwrap();
        rig.wait_until(|| rig.wire.sent().len() >= 2);
        assert!(
            rig.wire.sent().last().unwrap().contains("\"en\""),
            "热更新得真的生效：{:?}",
            rig.wire.sent()
        );

        // ② 打开本地回听：第二个播放汇开起来，链一动不动。
        rig.engine
            .apply(PipelineCommand::SetMonitorTranslation {
                session_id: session,
                enabled: true,
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.opens.load(Ordering::SeqCst) == 2);

        // ③ 关掉译文语音：主输出与回听都关，链一动不动。
        rig.engine
            .apply(PipelineCommand::SetTranslationAudio {
                session_id: session,
                voice: None,
                output_device: None,
            })
            .unwrap();
        rig.wait_until(|| rig.speaker.closes.load(Ordering::SeqCst) >= 1);
        rig.wait_until(|| {
            rig.wire
                .sent()
                .iter()
                .any(|f| f.contains("\"modalities\":[\"text\"]"))
        });

        // ④ 开闸：门开着才上传，链一动不动。
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: session,
                seq: 1,
                active: true,
            })
            .unwrap();
        rig.feed(loud_block());
        rig.wait_until(|| rig.gate_open() == Some(true));
        rig.wait_until(|| rig.wire.audio_frames() > 0);
        assert!(
            rig.wire.audio_frames() > 0,
            "门开了就该上传：{:?}",
            rig.wire.sent()
        );
        assert_eq!(
            *rig.builds.resample_seen.lock(),
            vec![0],
            "门开后重采样就该吃到音频，且始终是第 0 号实例"
        );

        // ⑤ 换门参数：换成恒开门、同时松手。恒开门不受 external_active 影响，
        // 所以音频要继续上传——这同时钉住 `set_config` 保留 `external_active`。
        rig.engine
            .apply(PipelineCommand::SetGateConfig {
                session_id: session,
                seq: 2,
                config: GateConfig::level(0.0),
            })
            .unwrap();
        rig.engine
            .apply(PipelineCommand::SetGateActive {
                session_id: session,
                seq: 3,
                active: false,
            })
            .unwrap();
        let uploaded = rig.wire.audio_frames();
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() > uploaded);
        assert!(
            rig.wire.audio_frames() > uploaded,
            "换门参数 + 松手之后恒开门仍要放行"
        );

        // 一句话收口：五个 `Note` 全发过了，链**从头到尾只建过一次**，
        // 真正干活的降噪器 / 重采样器也一直是第 0 号那一个。
        assert_eq!(
            rig.builds.denoise.load(Ordering::SeqCst),
            1,
            "不许重建：降噪"
        );
        assert_eq!(
            rig.builds.resample.load(Ordering::SeqCst),
            1,
            "不许重建：重采样"
        );
        assert_eq!(*rig.builds.denoise_seen.lock(), vec![0]);
        assert_eq!(*rig.builds.resample_seen.lock(), vec![0]);
        assert_eq!(rig.wire.connects.load(Ordering::SeqCst), 1, "全程不许重连");
        rig.engine.shutdown();
    }

    /// 读取口 `Runtime::op_timings` 必须**真出数**：一行一节、顺序照抄清单、
    /// 真跑过音频的行 `blocks > 0`、倍率非负可读。
    ///
    /// 它是**拉取式**的（不发事件），所以只能主动去账本取；取值那一刻的快照就是
    /// 500 ms 节流点上重建的那一份。
    #[test]
    fn op_timings_reports_one_row_per_installed_stage() {
        let rig = Rig::new();
        // 从账本这头起（`Rig::start` 绕过了账本，`on_*` 会被会话号挡住）。
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);

        // 起会话时那条 `emit_latency(true)` 已经报过一份：装几节就有几行，
        // 但还没跑过音频，所以每行 `blocks == 0`。
        // qemu（aarch64 CI）上首报可能晚于 `Ready` 一刻：契约是"起会话后会报"，
        // 不是" Ready 的同一微秒就有"（GitHub runner 负载波动已复现红一次）。
        rig.wait_until(|| rig.runtime.op_timings(Pipeline::Speak).is_some());
        let fresh = rig
            .runtime
            .op_timings(Pipeline::Speak)
            .expect("起会话就会报第一份计量");
        assert!(
            fresh.iter().all(|row| row.blocks == 0),
            "还没跑音频就不该有拍数：{fresh:?}"
        );

        // 清单说什么就是几行、什么顺序——计量行不是另写的一份。
        let config = rig.runtime.session_config(Pipeline::Speak);
        let manifest = Composition::of(&config, &HostFacts::all_wired(HostKind::Windows)).unwrap();
        let want: Vec<&'static str> = manifest.ops.iter().map(Op::kind).collect();
        assert_eq!(fresh.len(), want.len(), "一行一节");
        assert_eq!(fresh.iter().map(|row| row.op).collect::<Vec<_>>(), want);

        // 跑一块音频，再把 500 ms 节流推过去，读回来就该有真数据。
        rig.feed(loud_block());
        rig.clock.advance(600);
        rig.wait_until(|| {
            rig.runtime
                .op_timings(Pipeline::Speak)
                .is_some_and(|rows| rows.iter().all(|row| row.blocks > 0))
        });
        let rows = rig.runtime.op_timings(Pipeline::Speak).unwrap();

        let mono = rows
            .iter()
            .find(|row| row.op == "mono")
            .expect("有 mono 行");
        assert!(mono.blocks > 0, "真跑过音频就得有拍数");
        assert!(mono.realtime_percent() >= 0.0);
        // 每块 1920 样本 @ 48 kHz = 40 ms，出口音频时长对得上。
        assert_eq!(
            mono.audio_ns,
            mono.blocks * 1920 * 1_000_000_000 / mono.out_rate as u64,
            "出口音频时长 = 拍数 × 每块样本数 / 出口率"
        );
        assert_eq!(mono.out_rate, 48_000, "mono 的出口率就是采集率");
        let resample = rows
            .iter()
            .find(|row| row.op == "resample")
            .expect("有 resample 行");
        assert_eq!(resample.out_rate, 16_000, "重采样出口就是会话上行率");
        // 停掉之后这一格不跟着别的会话跑：会话号作废，迟到的快照会被丢掉。
        rig.engine.shutdown();
    }

    // --- 连不上 / 断线重连 / 死错误 ----------------------------------------

    #[test]
    fn being_stopped_during_connect_exits_without_crying_wolf() {
        let rig = Rig::new();
        // 连接会慢 120 ms，正好在这段窗口里插一刀 Stop。
        rig.wire.block_connect.store(true, Ordering::SeqCst);
        rig.runtime.start(Pipeline::Speak);
        rig.wait_until(|| rig.wire.connect_waiting.load(Ordering::SeqCst));

        // Stop 是握手式的：它会等工作线程收完尾才返回。
        rig.runtime.stop(Pipeline::Speak);
        assert!(rig.engine.workers.lock().is_empty(), "Stop 返回时人该走了");

        // 用户自己按的停，不该弹"连接失败"，也不该留个 Failed 状态。
        assert_eq!(
            rig.runtime.pipeline_state(Pipeline::Speak),
            PipelineState::Idle
        );
        assert!(
            !rig.events().iter().any(
                |e| matches!(e, Event::Notice { notice } if notice.severity == Severity::Error)
            ),
            "自己停的不该报错：{:?}",
            rig.events()
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_dropped_connection_reconnects_with_backoff() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        // 对端跑了：报重连中，然后自己接回来。
        rig.push_closed();
        rig.wait_until(|| rig.wire.connects.load(Ordering::SeqCst) >= 2);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);

        assert!(
            rig.events().iter().any(|e| matches!(
                e,
                Event::PipelineState {
                    state: PipelineState::Reconnecting,
                    ..
                }
            )),
            "断了要让用户看见在重连"
        );
        // 重连也要重新握手，不然服务端按默认配置来，翻译语言是错的。
        assert!(
            rig.wire
                .sent()
                .iter()
                .filter(|f| f.contains("session.update"))
                .count()
                >= 2,
            "重连后要重发握手"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_transient_connect_failure_is_retried() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);

        // 断线后第一次重连也失败（网还没回来），第二次才成。
        rig.wire.fail_connects.store(1, Ordering::SeqCst);
        rig.push_closed();
        rig.wait_until(|| rig.wire.connects.load(Ordering::SeqCst) >= 3);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        assert_ne!(
            rig.runtime.pipeline_state(Pipeline::Speak),
            PipelineState::Failed,
            "临时性的连不上不该判死"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_fatal_connect_error_fails_instead_of_retrying_forever() {
        let rig = Rig::new();
        rig.wire.fatal_connect.store(true, Ordering::SeqCst);
        rig.runtime.start(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Failed);

        // 密钥错了重连一万次也是这个结果：只连一次，然后报人话。
        assert_eq!(
            rig.wire.connects.load(Ordering::SeqCst),
            1,
            "死错误不许重试"
        );
        let error = rig.runtime.snapshot().speak.last_error.expect("该记下错误");
        assert_eq!(
            error.key,
            key::SERVER_INVALID_KEY,
            "得是给人看的话：{error:?}"
        );
        assert_eq!(
            error.detail.as_deref(),
            Some("invalid api-key"),
            "原文原样保留"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_fatal_server_error_kills_the_session_without_reconnecting() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);

        rig.push_message(
            r#"{"type":"error","error":{"code":"invalid_api_key","message":"Incorrect API key provided."}}"#,
        );
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Failed);

        // 死错误 = 收摊，不是重连。线程自己退出，但把手留在表里：让工作线程
        // 自己摘登记会跟持锁 join 的 start/stop 撞死锁，下一次 start 或
        // shutdown 顺手回收就行（那时 join 立刻返回）。
        rig.wait_until(|| rig.wire.closes.load(Ordering::SeqCst) == 1);
        assert_eq!(
            rig.wire.connects.load(Ordering::SeqCst),
            1,
            "死错误不许重连"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_soft_server_error_only_warns_and_keeps_running() {
        let rig = Rig::new();
        rig.boot(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Ready);
        rig.drain_events();

        rig.push_message(
            r#"{"type":"error","error":{"code":"rate_limit_exceeded","message":"too fast"}}"#,
        );
        rig.wait_until(|| {
            rig.events().iter().any(
                |e| matches!(e, Event::Notice { notice } if notice.severity == Severity::Warning),
            )
        });

        // 限流是能缓过来的，别把会话判死。
        assert_ne!(
            rig.runtime.pipeline_state(Pipeline::Speak),
            PipelineState::Failed
        );
        assert!(rig.engine.workers.lock().contains_key(&Pipeline::Speak));
        rig.engine.shutdown();
    }

    #[test]
    fn a_capture_failure_reports_a_readable_error() {
        let rig = Rig::new();
        rig.mic.fail.store(true, Ordering::SeqCst);
        rig.runtime.start(Pipeline::Speak);
        rig.wait_until(|| rig.runtime.pipeline_state(Pipeline::Speak) == PipelineState::Failed);

        let error = rig.runtime.snapshot().speak.last_error.expect("该记下错误");
        assert_eq!(error.key, key::CAPTURE_START_FAILED, "{error:?}");
        assert!(
            error
                .detail
                .as_deref()
                .is_some_and(|d| d.contains("microphone")),
            "诊断原文要原样带上：{error:?}"
        );
        rig.engine.shutdown();
    }

    #[test]
    fn a_broken_denoiser_degrades_instead_of_failing() {
        let rig = Rig::new();
        rig.dsp.fail.store(true, Ordering::SeqCst);
        let mut config = speak_config();
        config.gate_active = true;
        rig.start(config);

        // 降噪起不来就不降噪，会话照跑——总比彻底不能说话好。
        rig.feed(loud_block());
        rig.wait_until(|| rig.wire.audio_frames() >= 1);
        assert_eq!(rig.dsp.denoise_calls.load(Ordering::SeqCst), 0);
        rig.engine.shutdown();
    }

    #[test]
    fn shutdown_retires_every_worker() {
        let rig = Rig::new();
        rig.start(speak_config());
        rig.start(listen_config());
        assert_eq!(rig.engine.workers.lock().len(), 2);

        rig.engine.shutdown();
        assert!(rig.engine.workers.lock().is_empty(), "关店得把人都送走");
        assert!(rig.wire.closes.load(Ordering::SeqCst) >= 2, "socket 都得关");
    }
}
