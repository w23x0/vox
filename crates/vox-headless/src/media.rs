//! 媒体面的装配（S3 稿 §2.6.3）：起监听 / 出站池、token 三步、发布 `media.json`、关机擦除。
//!
//! 形状照 `vox-mcp` 那份控制面胶水：**起、注入、写/擦凭据文件、关机**，没有业务判断。
//! 凭据三步（§2.5.3，顺序定死）：① `SecretStore::load_secret("net_audio.token")`；
//! ② `None` 就 `random_token()` 生成 + `store_secret`（存不下 → 一条 journal 警告，
//! 继续用本次进程内的临时 token——"能听人说话"比"凭据跨重启稳定"重要）；
//! ③ 交给 [`MediaOptions`] / [`MediaOut::spawn`]。出站那侧另读 `net_audio.peer_token`
//! ——没有它 = 出站不启（`not_wired`，"没配对端凭据"是事实不是缺陷）。
//!
//! **为什么用 journal 行而不是 `Notice`**：无屏档装配期发的 Notice 只留在进程内账本里
//! （`README` §5 的既有口径——journal 里看不到），而"token 没存下 / 明文监听"这两件事
//! 恰恰必须被看见，所以这里直接 `tracing::warn` 进 journal。

use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use vox_core::composition::DEFAULT_PIPE;
use vox_core::pipeline::{CaptureFactory, NetOutFactory};
use vox_core::ports::{
    AudioChunk, CaptureFormat, CaptureSource, CaptureTarget, PortError, PortResult,
};
use vox_core::runtime::Runtime;
use vox_core::settings::NetSettings;
use vox_net::media::{pipe::PipeConfig, MediaListener, MediaOptions, MediaOut};

use crate::Error;

/// `media.json` 文件名（与 `control.json` 同目录，S3 稿 §2.6.3）。
/// 同机对端读它拿监听地址与本机 token；停服即擦（随进程起落的**发布面**，当不了凭据的家）。
pub const MEDIA_FILE: &str = "media.json";

/// 本机媒体面凭据的键（`SecretStore` 键值式，S3 稿 §2.5.3）。
pub const TOKEN_KEY: &str = "net_audio.token";
/// 出站对端凭据的键。对端把自己的 `net_audio.token` 值抄进我们的这一个键里。
pub const PEER_TOKEN_KEY: &str = "net_audio.peer_token";

/// 媒体面装配出来的那一份（进程一份）。**句柄在 = 位为真**（`net_in` / `net_out` 的定义者）。
pub struct MediaHandle {
    listener: Option<Arc<MediaListener>>,
    out: Option<Arc<MediaOut>>,
    /// 入站绑失败的原因（端口被占 → `busy`）。`None` = 没尝试绑，或绑上了。
    bind_error: Option<String>,
    /// 本次进程用的本机 token（擦 `media.json` 时比对"还是不是我们那份"）。
    token: String,
    media_file: PathBuf,
}

/// token 三步的前两步：读 → 没有就生成并存。返回 `(token, 是否存进了密钥库)`。
///
/// 存不下**不挡起服**（§2.5.3 的取舍）：journal 警告一条，用本次进程内的临时 token，
/// 代价只是对端要重抄一次。
fn load_or_make_token(runtime: &Runtime, key: &str, what: &str) -> Result<(String, bool), Error> {
    let store = runtime.secret_store();
    if let Some(store) = &store {
        if let Ok(Some(existing)) = store.load_secret(key) {
            if existing.len() == 43 {
                return Ok((existing, true));
            }
        }
    }
    let token = vox_net::media::random_token()?;
    let persisted = store
        .as_ref()
        .map(|store| store.store_secret(key, &token).is_ok())
        .unwrap_or(false);
    if !persisted {
        tracing::warn!(
            key,
            "{what}存不进密钥库（没有密钥库或写入失败）：这次用进程内临时 token，对端要重抄一次"
        );
    }
    Ok((token, persisted))
}

/// 设置 → 管子参数。`block_ms` 恒 20（与 `INPUT_BLOCK_MS` 同值，S3 稿 §2.3.1）。
fn pipe_config(net: &NetSettings) -> PipeConfig {
    PipeConfig {
        block_ms: 20,
        jitter_ms: net.jitter_ms,
        pad_ms: net.pad_ms,
        queue_ms: net.queue_ms,
        keepalive_ms: net.keepalive_ms,
        peer_timeout_ms: net.peer_timeout_ms,
    }
}

/// 起媒体面。`net.enabled` 为假、或 listen 与 peer 都没配 → `Ok(None)`（用户没开，不是失败）。
///
/// 入站与出站**互不挡**：绑失败不拖垮出站，出站没凭据不拖垮入站——各自的位各自如实报。
pub fn start(runtime: &Runtime, media_file: PathBuf) -> Result<Option<MediaHandle>, Error> {
    let settings = runtime.settings();
    let net = settings.net.clone();
    if !net.enabled {
        return Ok(None);
    }
    if net.listen.is_none() && net.peer.is_none() {
        tracing::info!("媒体面总闸开着，但 listen 与 peer 都没配：两位都会如实报 not_wired");
        return Ok(None);
    }

    let (token, _) = load_or_make_token(runtime, TOKEN_KEY, "媒体面本机凭据")?;

    // 入站：真的绑上才算（net_in 的定义者）。
    let mut bind_error = None;
    let listener = match net.listen.as_deref().map(str::parse::<SocketAddr>) {
        Some(Ok(addr)) => {
            if !addr.ip().is_loopback() {
                tracing::warn!(
                    %addr,
                    "媒体面在明文 ws:// 上监听非回环地址（S3 稿 §2.5.2）：对端仍必须过 token"
                );
            }
            let options = MediaOptions {
                listen: addr,
                rate_hz: net.rate_hz,
                token: token.clone(),
                allowed_origins: net.allowed_origins.clone(),
                pipe: pipe_config(&net),
            };
            match MediaListener::bind(options) {
                Ok(listener) => {
                    tracing::info!(addr = %listener.local_addr(), "媒体面入站已监听");
                    Some(Arc::new(listener))
                }
                Err(error) => {
                    tracing::error!(%error, "媒体面监听绑失败：net_in 将如实报 busy/not_wired");
                    bind_error = Some(error.to_string());
                    None
                }
            }
        }
        Some(Err(error)) => {
            tracing::warn!(%error, "net.listen 解析不成地址（normalize 之外的手改配置）：入站没起");
            None
        }
        None => None,
    };

    // 出站：起池才算（net_out 的定义者）。对端凭据**只读不造**——没有它 = 出站不启
    // （not_wired；"没配对端凭据"是事实不是缺陷，S3 稿 §2.6.3）。
    let peer_token = runtime
        .secret_store()
        .and_then(|store| store.load_secret(PEER_TOKEN_KEY).ok().flatten())
        .filter(|token| token.len() == 43);
    let out = match (&net.peer, peer_token) {
        (Some(peer), Some(peer_token)) => {
            match MediaOut::spawn(peer.clone(), peer_token, pipe_config(&net)) {
                Ok(out) => {
                    tracing::info!(peer, "媒体面出站池已起");
                    Some(Arc::new(out))
                }
                Err(error) => {
                    tracing::error!(%error, peer, "媒体面出站池起失败：net_out 将如实报 not_wired");
                    None
                }
            }
        }
        (Some(peer), None) => {
            tracing::warn!(
                peer,
                "对端凭据（{PEER_TOKEN_KEY}）没配：出站不启（net_out = not_wired）。\
                 把对端的媒体面 token 抄进密钥库后重启"
            );
            None
        }
        (None, _) => None,
    };

    if listener.is_none() && out.is_none() {
        return Ok(None);
    }

    // 发布面：只在真监听了才有意义（同机对端要的是"实际绑在哪"）。
    if let Some(listener) = &listener {
        write_media_json(
            &media_file,
            &listener.local_addr().to_string(),
            &token,
            net.rate_hz,
        )?;
    }

    Ok(Some(MediaHandle {
        listener,
        out,
        bind_error,
        token,
        media_file,
    }))
}

/// `media.json`：`{"listen":"127.0.0.1:47100","token":"<43>","pid":…,"rate_hz":16000}`。
/// 先写 `.tmp` 再 rename（与 `control.json` 同一套），Unix 下 `0600`。
fn write_media_json(path: &Path, listen: &str, token: &str, rate_hz: u32) -> Result<(), Error> {
    if let Some(dir) = path.parent() {
        if !dir.as_os_str().is_empty() {
            std::fs::create_dir_all(dir)?;
        }
    }
    let document = serde_json::json!({
        "listen": listen,
        "token": token,
        "pid": std::process::id(),
        "rate_hz": rate_hz,
    })
    .to_string();
    let temp = path.with_extension(format!("tmp{}", std::process::id()));
    {
        let mut file = create_owner_only(&temp)?;
        use std::io::Write as _;
        file.write_all(document.as_bytes())?;
        file.sync_all()?;
    }
    std::fs::rename(&temp, path)?;
    tracing::info!(media_file = %path.display(), "媒体面凭据已发布（同机对端读它）");
    Ok(())
}

#[cfg(unix)]
fn create_owner_only(path: &Path) -> std::io::Result<std::fs::File> {
    use std::os::unix::fs::OpenOptionsExt;
    std::fs::OpenOptions::new()
        .write(true)
        .create(true)
        .truncate(true)
        .mode(0o600)
        .open(path)
}

#[cfg(not(unix))]
fn create_owner_only(path: &Path) -> std::io::Result<std::fs::File> {
    std::fs::OpenOptions::new()
        .write(true)
        .create(true)
        .truncate(true)
        .open(path)
}

impl MediaHandle {
    /// 入站监听（`net_in` 的定义者）。`None` = 没配 / 绑失败 / 这个进程没起它。
    pub fn listener(&self) -> Option<&MediaListener> {
        self.listener.as_deref()
    }

    /// 出站池（`net_out` 的定义者）。
    pub fn out(&self) -> Option<&MediaOut> {
        self.out.as_deref()
    }

    /// 入站绑失败的原因（端口被占 → `busy`）。
    pub fn bind_error(&self) -> Option<&str> {
        self.bind_error.as_deref()
    }

    /// 入站监听的共享句柄（[`capture_dispatch`] 用）。
    pub fn listener_arc(&self) -> Option<Arc<MediaListener>> {
        self.listener.clone()
    }

    /// 出站工厂（`Deps.net_out`）。未知的 pipe 名**报错**，不静默当成 `default`（S3 稿 §2.3.1）。
    pub fn net_out_factory(&self) -> Option<NetOutFactory> {
        let out = self.out.clone()?;
        Some(Box::new(move |pipe: &str| {
            if pipe != DEFAULT_PIPE {
                return Err(PortError::new(format!(
                    "未知的媒体面管道 {pipe}（v1 只有 \"{DEFAULT_PIPE}\"）"
                )));
            }
            Ok(out.sink())
        }))
    }

    /// 媒体面统计（入站优先；只有出站时报出站的）。进 journal 的结构化事件，不进位。
    pub fn stats(&self) -> Option<vox_net::media::pipe::PipeStats> {
        self.listener
            .as_ref()
            .map(|listener| listener.stats())
            .or_else(|| self.out.as_ref().map(|out| out.stats()))
    }

    /// 收摊：先断连接（回调保证不再触发），再擦自己写的 `media.json`。
    /// 只删**还是我们那一份**的（token 相同）——别把后起实例的发布面擦了。
    pub fn shutdown(&self) {
        if let Some(listener) = &self.listener {
            listener.shutdown();
        }
        if let Some(out) = &self.out {
            out.shutdown();
        }
        if let Ok(text) = std::fs::read_to_string(&self.media_file) {
            let ours = serde_json::from_str::<serde_json::Value>(&text)
                .ok()
                .and_then(|document| {
                    document
                        .get("token")
                        .and_then(serde_json::Value::as_str)
                        .map(str::to_string)
                })
                .as_deref()
                == Some(&self.token);
            if ours {
                let _ = std::fs::remove_file(&self.media_file);
            }
        }
    }
}

/// 采集分派壳（S3 稿 §2.6.3 `capture_factory` 的落法）：目标在 `start` 才知道，
/// 所以包着一对源按目标转发。`Net` 目标走媒体面，其余走设备那份——**不静默换源**。
///
/// 自由函数 + **无条件消费**设备工厂：装配层无论媒体面起没起都把 `ports.capture` 递进来
/// （`None` 监听 = 纯透传给设备那份），免得"条件性搬移字段"卡借用检查。
pub fn capture_dispatch(
    device: CaptureFactory,
    listener: Option<Arc<MediaListener>>,
) -> CaptureFactory {
    Box::new(move || {
        Box::new(DispatchSource {
            listener: listener.clone(),
            device: device(),
            active: None,
        }) as Box<dyn CaptureSource>
    })
}

/// 采集分派壳的实体：一对源按目标转发。
struct DispatchSource {
    listener: Option<Arc<MediaListener>>,
    device: Box<dyn CaptureSource>,
    /// `Net` 那次 `start` 造出来的腿级源；`stop` 时收掉。
    active: Option<Box<dyn CaptureSource>>,
}

impl CaptureSource for DispatchSource {
    fn start(
        &mut self,
        target: &CaptureTarget,
        block_ms: u32,
        on_chunk: Box<dyn FnMut(AudioChunk) + Send>,
    ) -> PortResult<CaptureFormat> {
        match target {
            CaptureTarget::Net { pipe } => {
                let listener = self.listener.as_ref().ok_or_else(|| {
                    PortError::new("这台设备没起媒体面（监听没绑上），网络采集没有定义者。")
                })?;
                if pipe != DEFAULT_PIPE {
                    return Err(PortError::new(format!(
                        "未知的媒体面管道 {pipe}（v1 只有 \"{DEFAULT_PIPE}\"）"
                    )));
                }
                let mut source = listener.capture();
                let format = source.start(target, block_ms, on_chunk)?;
                self.active = Some(source);
                Ok(format)
            }
            _ => self.device.start(target, block_ms, on_chunk),
        }
    }

    fn stop(&mut self) {
        if let Some(source) = self.active.as_mut() {
            source.stop();
        }
        self.active = None;
        self.device.stop();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use vox_core::ports::SecretStore;
    use vox_core::Settings;

    /// 测试用密钥库：键值进内存 map（`SecretStore` 的最小实现）。
    struct MemoryStore(std::sync::Mutex<std::collections::BTreeMap<String, String>>);

    impl MemoryStore {
        fn new() -> Self {
            Self(std::sync::Mutex::new(std::collections::BTreeMap::new()))
        }
        fn get(&self, key: &str) -> Option<String> {
            self.0.lock().expect("锁").get(key).cloned()
        }
    }

    impl SecretStore for MemoryStore {
        fn load_api_key(&self) -> PortResult<Option<String>> {
            Ok(self.get("api-key"))
        }
        fn store_api_key(&self, key: &str) -> PortResult<()> {
            self.0
                .lock()
                .expect("锁")
                .insert("api-key".into(), key.into());
            Ok(())
        }
        fn clear_api_key(&self) -> PortResult<()> {
            self.0.lock().expect("锁").remove("api-key");
            Ok(())
        }
        fn load_secret(&self, key: &str) -> PortResult<Option<String>> {
            Ok(self.get(key))
        }
        fn store_secret(&self, key: &str, value: &str) -> PortResult<()> {
            self.0.lock().expect("锁").insert(key.into(), value.into());
            Ok(())
        }
        fn clear_secret(&self, key: &str) -> PortResult<()> {
            self.0.lock().expect("锁").remove(key);
            Ok(())
        }
    }

    fn runtime(settings: Settings) -> (Runtime, Arc<MemoryStore>) {
        let store = Arc::new(MemoryStore::new());
        let runtime = Runtime::new(settings, vox_host::clock::local_clock());
        runtime.set_secret_store(Arc::clone(&store) as Arc<dyn SecretStore>);
        (runtime, store)
    }

    fn media_dir(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("vb-media-{}-{name}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("建临时目录");
        dir
    }

    /// 总闸关着 → `Ok(None)`：不是失败，是"用户没开"。
    #[test]
    fn media_plane_disabled_starts_nothing() {
        let (runtime, _store) = runtime(Settings::default());
        let handle = start(&runtime, media_dir("off").join(MEDIA_FILE)).expect("不该报错");
        assert!(handle.is_none(), "总闸关着不许起媒体面");
    }

    /// 开了入站：监听真的绑上（net_in 的定义者）、`media.json` 发布 0600、
    /// token 持久化进密钥库——第二次 start 用的是同一串。
    #[test]
    fn media_plane_binds_publishes_and_persists_the_token() {
        let mut settings = Settings::default();
        settings.net.enabled = true;
        settings.net.listen = Some("127.0.0.1:0".to_string());
        let dir = media_dir("bind");
        let (runtime, store) = runtime(settings);

        let handle = start(&runtime, dir.join(MEDIA_FILE))
            .expect("装配不报错")
            .expect("开了入站该有句柄");
        assert!(handle.listener().is_some(), "监听绑上了才叫起");
        assert!(handle.out().is_none(), "没配对端就不该有出站");

        let document: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(dir.join(MEDIA_FILE)).expect("发布面"))
                .expect("发布面是 JSON");
        let published_token = document["token"].as_str().expect("token").to_string();
        assert_eq!(published_token.len(), 43, "token 是 32 字节 base64url");
        assert_eq!(document["pid"].as_u64(), Some(std::process::id().into()));
        assert_eq!(document["rate_hz"].as_u64(), Some(16_000));
        assert_eq!(
            store.get(TOKEN_KEY).as_deref(),
            Some(published_token.as_str()),
            "token 持久化进密钥库"
        );

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(dir.join(MEDIA_FILE))
                .expect("发布面文件")
                .permissions()
                .mode();
            assert_eq!(mode & 0o777, 0o600, "发布面带 token，必须 0600");
        }

        // 第二次 start：沿用密钥库里那串（跨重启配对的最小可用）。
        drop(handle);
        let handle = start(&runtime, dir.join(MEDIA_FILE))
            .expect("装配不报错")
            .expect("该有句柄");
        let document: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(dir.join(MEDIA_FILE)).expect("发布面"))
                .expect("发布面是 JSON");
        assert_eq!(document["token"].as_str(), store.get(TOKEN_KEY).as_deref());

        // 收摊：连接断、自己写的那份发布面擦掉、密钥库里的长期 token **留下**。
        handle.shutdown();
        assert!(!dir.join(MEDIA_FILE).exists(), "停服擦发布面");
        assert!(store.get(TOKEN_KEY).is_some(), "长期 token 不随停服消失");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 出站没配对端凭据 → 出站不启（`not_wired`），但入站照起——两边互不挡。
    #[test]
    fn media_plane_out_without_peer_token_does_not_block_in() {
        let mut settings = Settings::default();
        settings.net.enabled = true;
        settings.net.listen = Some("127.0.0.1:0".to_string());
        settings.net.peer = Some("ws://127.0.0.1:1/audio".to_string());
        let dir = media_dir("no-peer");
        let (runtime, store) = runtime(settings);

        let handle = start(&runtime, dir.join(MEDIA_FILE))
            .expect("装配不报错")
            .expect("入站起了就有句柄");
        assert!(handle.listener().is_some(), "入站不看出站脸色");
        assert!(handle.out().is_none(), "对端凭据没配：出站不启");

        // 把对端凭据补进密钥库：出站就能起了。
        store
            .store_secret(PEER_TOKEN_KEY, &"A".repeat(43))
            .expect("存对端凭据");
        let handle = start(&runtime, dir.join(MEDIA_FILE))
            .expect("装配不报错")
            .expect("该有句柄");
        assert!(
            handle.out().is_some(),
            "凭据补上后出站该起（池起来 = net_out 定义者）"
        );
        handle.shutdown();
        std::fs::remove_dir_all(&dir).ok();
    }
}
