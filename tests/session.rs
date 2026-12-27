//! A real local socket exercises the SDK without KVM, root or provider credentials.
#![cfg(all(target_os = "linux", feature = "test-support"))]
use anyhow::{Result, ensure};
use sandbox_hub::{Backend, Events, Launch, Project, Session, Transport, model};
use serde_json::{Value, json};
use std::{fs, path::PathBuf, time::Duration};
use tokio::{
    io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader},
    net::{UnixListener, UnixStream},
    time::timeout,
};

struct Fixture(PathBuf);
impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

async fn channel(listener: &UnixListener, expected: &str) -> Result<UnixStream> {
    let (socket, _) = listener.accept().await?;
    let mut line = String::new();
    let mut socket = BufReader::new(socket);
    socket.read_line(&mut line).await?;
    ensure!(
        line.starts_with("HUB1 ") && line.ends_with(expected),
        "wrong command: {line}"
    );
    let mut socket = socket.into_inner();
    socket.write_all(b"OK\n").await?;
    Ok(socket)
}

async fn helper(listener: &UnixListener, acp: bool) -> Result<()> {
    let mut lease = channel(listener, &format!(" 1 {}\n", "b".repeat(64))).await?;
    let mut control = BufReader::new(channel(listener, " 5000\n").await?);
    let mut line = String::new();
    control.read_line(&mut line).await?;
    let hello: Value = serde_json::from_str(&line)?;
    assert_eq!(hello["access"], "ro");
    assert_eq!(hello["agent"], if acp { "codex" } else { "shell" });
    assert!(!line.contains("private-api-key"));
    let _files = channel(listener, " 5001\n").await?;
    let _model = if acp {
        Some(channel(listener, " 5002\n").await?)
    } else {
        None
    };
    control.get_mut().write_all(b"READY\n").await?;
    if acp {
        let mut stream = channel(listener, " 5003\n").await?;
        assert_eq!(stream.read_u8().await?, 42);
        stream.write_u8(43).await?;
    } else {
        let mut stream = channel(listener, " 5004\n").await?;
        assert_eq!(stream.read_u8().await?, 0);
        assert_eq!(stream.read_u32().await?, 5);
        assert_eq!(stream.read_u8().await?, 1);
        assert_eq!(stream.read_u16().await?, 90);
        assert_eq!(stream.read_u16().await?, 32);
        assert_eq!(stream.read_u32().await?, 2);
        assert_eq!(stream.read_u8().await?, 0);
        assert_eq!(stream.read_u8().await?, b'x');
        stream.write_all(b"y").await?;
        let mut viewer = channel(listener, " 5004\n").await?;
        assert_eq!(viewer.read_u8().await?, 1);
        assert!(viewer.read_u8().await.is_err());
    }
    line.clear();
    control.read_line(&mut line).await?;
    assert_eq!(line, "STOP\n");
    control.get_mut().write_all(b"EXIT\n").await?;
    assert_eq!(lease.read_u8().await?, b'!');
    lease.write_all(b"OK\n").await?;
    Ok(())
}

struct Client<'a>(&'a Session);
impl Events for Client<'_> {
    async fn ready(&self, stream: Option<UnixStream>) -> Result<()> {
        if let Some(mut acp) = stream {
            assert!(self.0.terminal(false).await.is_err());
            acp.write_u8(42).await?;
            assert_eq!(acp.read_u8().await?, 43);
        } else {
            let mut tty = self.0.terminal(false).await?;
            assert!(self.0.terminal(false).await.is_err());
            assert!(tty.resize(0, 1).await.is_err());
            tty.resize(90, 32).await?;
            tty.input(b"x").await?;
            let mut byte = [0; 1];
            assert_eq!(tty.read(&mut byte).await?, 1);
            assert_eq!(&byte, b"y");
            let mut viewer = self.0.terminal(true).await?;
            assert!(viewer.input(b"deny").await.is_err());
            assert!(viewer.resize(90, 32).await.is_err());
        }
        self.0.stop();
        Ok(())
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn both_transports_stop_without_leaking_a_lease() -> Result<()> {
    let temp = Fixture(std::env::temp_dir().join(format!("sbx-{:x}", rand::random::<u64>())));
    fs::create_dir(&temp.0)?;
    fs::create_dir(temp.0.join("project"))?;
    let path = temp.0.join("socket");
    let listener = UnixListener::bind(&path)?;
    Backend::set_test_socket(path);
    let backend = Backend::new(&temp.0);
    for acp in [false, true] {
        let model = if acp {
            let input: model::Input = serde_json::from_value(
                json!({"endpoint":"https://example.org/v1","model":"test","apiKey":"private-api-key"}),
            )?;
            Some(input.update("codex", None)?)
        } else {
            None
        };
        let launch = Launch {
            id: &"a".repeat(32),
            image_id: &"b".repeat(64),
            generation: 1,
            transport: if acp {
                Transport::Acp
            } else {
                Transport::Terminal
            },
            agent: if acp { "codex" } else { "shell" },
            readonly: true,
            project: Project::open(
                &temp.0,
                &temp.0.join("data"),
                &temp.0.join("private"),
                "project",
            )?,
            model,
        };
        let session = Session::new();
        let client = Client(&session);
        let (outcome, server) = timeout(Duration::from_secs(5), async {
            tokio::join!(
                session.run(&backend, launch, &client),
                helper(&listener, acp)
            )
        })
        .await?;
        server?;
        outcome.result?;
        assert!(!outcome.unreaped);
        assert!(session.terminal(false).await.is_err());
    }
    Ok(())
}
