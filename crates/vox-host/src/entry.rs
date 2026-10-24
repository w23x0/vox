//! 宿主入口注入进来的那一份。
//!
//! [`HostPorts`] **只放"本机有什么"，不放"这个进程怎么活"**：档位与事实、时钟、密钥后端、
//! 三个端口工厂、启动提示。窗口 / 托盘 / 热键 / 悬浮 / 虚拟麦 / 头显 / 设备轮询
//! 那些宿主特有的步骤**不进这里**——它们要么只在桌面有，要么只在无屏有，共享一份等于给
//! 另一档塞一个不启动的线程。
//!
//! **传输工厂也不在字段里**，它是 [`HostPorts::engine`] / [`HostPorts::deps`] 的参数：
//! tokio `Handle` 属于"这个进程怎么活"（桌面复用 Tauri 那一个 runtime，无屏自建一个），
//! 而它的句柄**不保活** runtime，保活必须留在入口（无屏的 `Daemon._net`）。做成参数而不是
//! 字段，就是让这一层连"进程怎么活"都碰不着。

use std::sync::Arc;

use vox_core::capability::HostFacts;
use vox_core::composition::HostKind;
use vox_core::pipeline::{
    CaptureFactory, Deps, NetOutFactory, PipelineEngine, PlaybackFactory, ResampleFactory,
    TransportFactory,
};
use vox_core::ports::{Clock, DeviceRegistry};
use vox_core::runtime::{PipelineControl, Runtime};
use vox_core::Settings;

use crate::secrets::SecretBackend;

/// 媒体面在装引擎那一刻的两处覆盖（S3 稿 §2.6.3：`Daemon::start` 那一步）。
///
/// 桌面档与报告模式传 [`MediaOverrides::NONE`]：采集照走设备那份、不出网。
#[derive(Default)]
pub struct MediaOverrides {
    /// 替换设备采集工厂。无屏档传媒体面的**分派壳**（`CaptureTarget::Net` → 媒体面监听，
    /// 其余 → 设备那份——壳里已经包好了），桌面不传。
    pub capture: Option<CaptureFactory>,
    /// 媒体面出站工厂（`Deps.net_out`）。无屏档出站池起来了才有。
    pub net_out: Option<NetOutFactory>,
}

impl MediaOverrides {
    /// 桌面 / 报告模式的那一档：不覆盖任何东西。
    pub fn none() -> Self {
        Self::default()
    }
}

/// 宿主入口注入进来的那一份。
///
/// `facts` 用 `fn(&Settings)` 而不是值：`host_facts()` 在桌面每 4 秒被设备轮询线程读一次，
/// 函数指针让那份"每 tick 重算"的语义保持原样；参数是设置，因为媒体面两位的
/// `disabled` / `not_wired` 之分要看 `Settings.net.enabled`（S3 稿 §2.2.3）。
///
/// **没有 `Clone`**：三个工厂是 `Box<dyn Fn…>`，按 §3.3 的说法它们"不是 `Clone`"，
/// 所以这一份只能**按值建好、按引用用**（`Core::assemble(&ports, …)`）。设计稿 §3.3 上那行
/// `#[derive(Clone)]` 与它自己的注释互相矛盾——按注释办。
pub struct HostPorts {
    /// 声明自己是哪一档。桌面 = `platform::host_kind`；无屏 = 自己的 `platform::host_kind`。
    pub kind: fn() -> HostKind,
    /// 报这台机器现在的事实（**只报"关掉的位"**，位由芯算）。
    pub facts: fn(&Settings) -> HostFacts,
    /// 本机时钟。
    pub clock: Arc<dyn Clock>,
    /// 密钥后端。见 [`SecretBackend`]。
    pub secret: SecretBackend,
    /// 采集 / 播放 / **重采样** / 设备目录四样。**由入口建好后按值交进来**
    /// （`CaptureFactory` 等是 `Box<dyn Fn…>`，不是 `Clone`）。
    pub capture: CaptureFactory,
    pub playback: PlaybackFactory,
    /// **上行重采样工厂**。桌面传 `vox_dsp::ports::resample_factory()`（逐字等于引入这一格之前），
    /// 无屏传便宜档（`cheap_resample_factory()`，或按 `VOX_RESAMPLE_QUALITY` 选出来的那一档）。
    ///
    /// 为什么是字段而不是 [`HostPorts::deps`] 的一个参数：`deps(self, transport)` **消费掉**
    /// `self`，而 `Core::assemble(&ports, …)` 之后还要拿同一份 `ports` 装引擎。加参数就得把
    /// `assemble` 的签名一路改下去——那是**两份装配点都要动**的形状。做成字段则是
    /// **每个装配点自己决定**，与 `capture` / `playback` 两个工厂同一个形状
    /// （`docs/plans/S4-C-GATE-RESAMPLE.md` §3.4）。
    pub resample: ResampleFactory,
    pub registry: Arc<dyn DeviceRegistry>,
    /// 启动期要告诉用户的话（进 `Notice` / journal，不弹窗）。
    pub startup_notes: fn() -> Vec<vox_core::Msg>,
}

impl HostPorts {
    /// 引擎要的五个工厂。**降噪不来自入口**：它在 S4-A 之后由 `vox-dsp` 直接提供
    /// （`vox_dsp::ports::denoise_factory`），入口对那一节没有发言权。
    /// **重采样来自入口**（[`HostPorts::resample`]）：它的档位是"这一档构建"的事实，
    /// 只有装端口的人知道。
    ///
    /// `media` 是媒体面的两处覆盖（S3 稿 §2.6.3）：无屏档把分派壳与出站工厂从这里递进来，
    /// 桌面传 [`MediaOverrides::none`]。消费掉 `self`（四个工厂是 `Box<dyn Fn…>`，
    /// 不是 `Clone`），所以这一份**建一次、用一次**：[`Core::assemble`](crate::Core::assemble)
    /// 只读它，装引擎才是把它吃掉的那一步。
    pub fn deps(self, transport: TransportFactory, media: MediaOverrides) -> Deps {
        let Self {
            capture,
            playback,
            resample,
            ..
        } = self;
        deps_from(transport, capture, playback, resample, media)
    }

    /// `PipelineEngine::new` + 把引擎注入账本（`Runtime` 只认 [`PipelineControl`]）。
    /// 桌面是 `lib.rs` 的第 5 步、无屏是 `Daemon::start`，两边逐条同形。
    pub fn engine(
        self,
        runtime: &Runtime,
        transport: TransportFactory,
        media: MediaOverrides,
    ) -> Arc<PipelineEngine> {
        let Self {
            capture,
            playback,
            resample,
            ..
        } = self;
        engine_from(runtime, transport, capture, playback, resample, media)
    }
}

/// [`HostPorts::deps`] 的自由函数形式：三个工厂按值递进来。
///
/// 之所以存在：无屏档的 `Daemon::start` 要**先解构** `HostPorts`（媒体面分派壳要消费
/// `capture`，而结构体字段的部分搬移会让"整份再交给 `engine(self)`"过不了借用检查），
/// 解构之后就得有一条不要求整份 `self` 的路。桌面档照旧走 [`HostPorts::engine`]。
pub fn deps_from(
    transport: TransportFactory,
    capture: CaptureFactory,
    playback: PlaybackFactory,
    resample: ResampleFactory,
    media: MediaOverrides,
) -> Deps {
    Deps {
        transport,
        capture: media.capture.unwrap_or(capture),
        playback,
        net_out: media.net_out,
        denoise: vox_dsp::ports::denoise_factory(),
        // 回声消除与降噪一样来自 `vox-dsp`（`sonora-aec3` 的那一层在那边），
        // 入口对它没有发言权。
        aec: vox_dsp::ports::aec_factory(),
        resample,
    }
}

/// [`HostPorts::engine`] 的自由函数形式（存在理由同 [`deps_from`]）。
pub fn engine_from(
    runtime: &Runtime,
    transport: TransportFactory,
    capture: CaptureFactory,
    playback: PlaybackFactory,
    resample: ResampleFactory,
    media: MediaOverrides,
) -> Arc<PipelineEngine> {
    let engine = PipelineEngine::new(
        runtime.clone(),
        deps_from(transport, capture, playback, resample, media),
    );
    runtime.set_control(Arc::clone(&engine) as Arc<dyn PipelineControl>);
    engine
}
