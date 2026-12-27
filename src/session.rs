//! The platform lease, project and model channels have the same lifetime as the guest.
use crate::{Backend, Project, Terminal, backend::Machine, model};
use anyhow::{Context, Result, ensure};
use serde_json::json;
use std::{
    future::Future,
    sync::{
        Arc, OnceLock,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    sync::{RwLock, Semaphore, watch},
    task::JoinSet,
    time::{Instant, sleep, timeout, timeout_at},
};

const BOOT: Duration = Duration::from_secs(30);
const GRACE: Duration = Duration::from_secs(5);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Transport {
    Terminal,
    Acp,
}

/// One generation of an existing or new disk. Reuse the same disk ID and
/// signed image to resume it. Only one generation may be active at a time.
pub struct Launch<'a> {
    pub id: &'a str,
    pub generation: u64,
    pub image_id: &'a str,
    pub agent: &'a str,
    pub transport: Transport,
    pub readonly: bool,
    pub project: Project,
    pub model: Option<model::Config>,
}

impl Launch<'_> {
    fn validate(&self) -> Result<()> {
        match &self.model {
            None => ensure!(
                self.agent == "shell" && self.transport == Transport::Terminal,
                "model required"
            ),
            Some(c) => ensure!(
                model::supported(self.agent) && c.agent == self.agent,
                "model agent mismatch"
            ),
        }
        Ok(())
    }
}

/// Integration hooks. Return from ready after handing off the ACP stream
/// or signalling that the terminal is available. A stop can cancel ready.
pub trait Events: Sync {
    fn ready(&self, acp: Option<UnixStream>) -> impl Future<Output = Result<()>> + Send;
    fn close(&self) -> impl Future<Output = ()> + Send {
        async {}
    }
}

/// If unreaped is true, keep the slot reserved until Backend::recover succeeds.
pub struct Outcome {
    pub result: Result<()>,
    pub unreaped: bool,
}

/// A single-use lease for one launch. No background process is started by new().
pub struct Session {
    started: AtomicBool,
    stop: watch::Sender<bool>,
    machine: OnceLock<RwLock<Machine>>,
    writer: Arc<Semaphore>,
    viewers: Arc<Semaphore>,
    terminal_ready: AtomicBool,
}

impl Default for Session {
    fn default() -> Self {
        Self::new()
    }
}

impl Session {
    pub fn new() -> Self {
        Self {
            started: AtomicBool::new(false),
            stop: watch::channel(false).0,
            machine: OnceLock::new(),
            writer: Arc::new(Semaphore::new(1)),
            viewers: Arc::new(Semaphore::new(7)),
            terminal_ready: AtomicBool::new(false),
        }
    }

    pub fn stop(&self) {
        self.stop.send_replace(true);
    }

    /// A protocol client can request shutdown by sending true.
    pub fn stop_handle(&self) -> watch::Sender<bool> {
        self.stop.clone()
    }

    pub async fn stopping(&self) {
        let _ = self.stop.subscribe().wait_for(|v| *v).await;
    }

    /// Open a PTY for the active terminal. Dropping the handle frees its slot.
    pub async fn terminal(&self, readonly: bool) -> Result<Terminal> {
        ensure!(
            self.terminal_ready.load(Ordering::Acquire),
            "Terminal chưa sẵn sàng"
        );
        let slots = if readonly {
            &self.viewers
        } else {
            &self.writer
        };
        let permit = slots.clone().try_acquire_owned()?;
        timeout(GRACE, async {
            Terminal::open(self.connect(5004).await?, readonly, permit).await
        })
        .await
        .context("Guest không phản hồi")?
    }

    async fn connect(&self, port: u32) -> Result<UnixStream> {
        let machine = self.machine.get().context("MicroVM chưa khởi động")?;
        loop {
            ensure!(!*self.stop.borrow(), "MicroVM đã dừng");
            if let Ok(socket) = machine.read().await.connect(port).await {
                return Ok(socket);
            }
            // The VMM can be listening before guest init has bound AF_VSOCK.
            sleep(Duration::from_millis(100)).await;
        }
    }

    async fn boot(
        &self,
        launch: Launch<'_>,
        events: &impl Events,
        jobs: &mut JoinSet<Result<()>>,
    ) -> Result<UnixStream> {
        let mut control = self.connect(5000).await?;
        let init = json!({
            "version": 1,
            "transport": if launch.transport == Transport::Acp { "acp" } else { "terminal" },
            "agent": launch.agent,
            "access": if launch.readonly { "ro" } else { "rw" },
            "model": launch.model.as_ref().map(|c| c.model.as_str()).unwrap_or_default()
        });
        control.write_all(format!("{init}\n").as_bytes()).await?;
        jobs.spawn(
            launch
                .project
                .serve(self.connect(5001).await?, launch.readonly),
        );
        if let Some(config) = launch.model {
            jobs.spawn(model::serve(config, self.connect(5002).await?));
        }
        let mut ready = [0; 6];
        control
            .read_exact(&mut ready)
            .await
            .context("Guest không sẵn sàng")?;
        ensure!(&ready == b"READY\n", "Sai giao thức guest");
        let acp = match launch.transport {
            Transport::Acp => Some(self.connect(5003).await?),
            Transport::Terminal => {
                self.terminal_ready.store(true, Ordering::Release);
                None
            }
        };
        events.ready(acp).await?;
        Ok(control)
    }

    async fn monitor(
        &self,
        backend: &Backend,
        launch: Launch<'_>,
        events: &impl Events,
        closed: &mut bool,
    ) -> Result<()> {
        let deadline = Instant::now() + BOOT;
        // Collect a pending START even on cancellation so recovery cannot race disk allocation.
        let machine = timeout_at(
            deadline,
            backend.start(launch.id, launch.generation, launch.image_id),
        )
        .await
        .context("Quá hạn chờ launcher MicroVM")??;
        ensure!(
            self.machine.set(RwLock::new(machine)).is_ok(),
            "MicroVM đã tồn tại"
        );
        let mut jobs = JoinSet::new();
        let mut control = tokio::select! {
            biased;
            _ = self.stopping() => return Ok(()),
            result = timeout_at(deadline, self.boot(launch, events, &mut jobs)) =>
                result.context("Khởi động MicroVM quá 30 giây")??,
        };
        let mut exit = [0; 5];
        tokio::select! {
            biased;
            _ = self.stopping() => {
                *closed = true;
                timeout(GRACE, events.close()).await.context("Quá hạn đóng phiên")?;
                // Keep file I/O alive through the final guest sync.
                timeout(GRACE, async {
                    control.write_all(b"STOP\n").await?;
                    control.read_exact(&mut exit).await
                }).await.context("Quá hạn dừng, có thể đang ghi dở file")??;
            },
            result = control.read_exact(&mut exit) => {
                result.context("Mất kết nối MicroVM, kiểm tra file đang ghi")?;
            },
            _ = jobs.join_next() => {
                // A broker EOF can precede the final control frame.
                timeout(Duration::from_millis(500), control.read_exact(&mut exit)).await.context("Mất kênh file hoặc model")??;
            },
        }
        ensure!(&exit == b"EXIT\n", "Guest dừng bất thường");
        jobs.shutdown().await;
        Ok(())
    }

    /// Run to completion on a multi-thread Tokio runtime. Call stop() from a
    /// different task for graceful shutdown. Do not abort the run future.
    pub async fn run(
        &self,
        backend: &Backend,
        launch: Launch<'_>,
        events: &impl Events,
    ) -> Outcome {
        if self.started.swap(true, Ordering::AcqRel) {
            return Outcome {
                result: Err(anyhow::anyhow!("session already used")),
                unreaped: false,
            };
        }
        if let Err(error) = launch.validate() {
            self.stop();
            return Outcome {
                result: Err(error),
                unreaped: false,
            };
        }
        if *self.stop.borrow() {
            return Outcome {
                result: Ok(()),
                unreaped: false,
            };
        }
        let id = launch.id;
        let mut closed = false;
        let mut result = self.monitor(backend, launch, events, &mut closed).await;
        self.stop();
        if !closed && timeout(GRACE, events.close()).await.is_err() && result.is_ok() {
            result = Err(anyhow::anyhow!("Quá hạn đóng phiên"));
        }
        let stopped = match self.machine.get() {
            Some(machine) => machine.write().await.stop().await,
            None => Err(anyhow::anyhow!("Chưa nhận được trạng thái VM")),
        };
        let unreaped = stopped.is_err() && backend.recover(id).await.is_err();
        Outcome { result, unreaped }
    }
}
