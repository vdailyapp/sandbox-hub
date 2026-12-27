//! Probe the local installation. Pass a project to run an offline read-only shell check.
use anyhow::{Context, Result, ensure};
use sandbox_hub::{Backend, Events, Launch, Project, Session, Transport};
use std::{
    path::PathBuf,
    sync::atomic::{AtomicBool, Ordering},
    time::Duration,
};
use tokio::{net::UnixStream, time::timeout};

struct Check<'a>(&'a Session, AtomicBool);
impl Events for Check<'_> {
    async fn ready(&self, _: Option<UnixStream>) -> Result<()> {
        let mut terminal = self.0.terminal(false).await?;
        // Wait for the prompt so tmux has finished configuring its PTY.
        let mut buf = [0; 4096];
        ensure!(terminal.read(&mut buf).await? > 0, "terminal closed");
        terminal
            .input(b"test -d /workspace && printf 'sandbox_%s\\n' ready\r")
            .await?;
        let mut data = Vec::new();
        let marker = b"sandbox_ready";
        while data.len() < 128 * 1024 {
            let n = terminal.read(&mut buf).await?;
            ensure!(n > 0, "terminal closed");
            data.extend_from_slice(&buf[..n]);
            if data.windows(marker.len()).any(|part| part == marker) {
                self.1.store(true, Ordering::Release);
                self.0.stop();
                return Ok(());
            }
        }
        anyhow::bail!("no response from guest")
    }
}

#[tokio::main]
async fn main() -> Result<()> {
    let mut args = std::env::args_os().skip(1);
    let home = PathBuf::from(std::env::var_os("HOME").context("HOME is required")?);
    let data = home.join(".sandbox-hub");
    let backend = Backend::new(&data);
    let catalog = backend.probe().await?;
    println!("{} {} {:?}", sandbox_hub::NAME, catalog.id, catalog.agents);
    let Some(path) = args.next() else {
        return Ok(());
    };
    ensure!(args.next().is_none(), "pass one project directory");
    let path = PathBuf::from(path).canonicalize()?;
    let dir = path
        .file_name()
        .and_then(|s| s.to_str())
        .context("invalid project directory")?;
    let project = Project::open(
        path.parent().context("missing parent")?,
        &data,
        &home.join(".config"),
        dir,
    )?;
    let id = format!("{:032x}", rand::random::<u128>());
    let launch = Launch {
        id: &id,
        generation: 1,
        image_id: &catalog.id,
        agent: "shell",
        transport: Transport::Terminal,
        readonly: true,
        project,
        model: None,
    };
    let session = Session::new();
    let check = Check(&session, AtomicBool::new(false));
    let run = session.run(&backend, launch, &check);
    tokio::pin!(run);
    let outcome = match timeout(Duration::from_secs(40), &mut run).await {
        Ok(end) => end,
        Err(_) => {
            session.stop();
            run.await
        }
    };
    ensure!(!outcome.unreaped, "could not reclaim {id}");
    backend.destroy(&id).await?;
    outcome.result?;
    ensure!(
        check.1.load(Ordering::Acquire),
        "guest did not confirm the project mount"
    );
    println!("Shell check completed");
    Ok(())
}
