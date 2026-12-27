//! The start pipe is a lease. Losing it (including during startup) stops that
//! generation. A separate stream per port keeps file I/O off the control path.
use anyhow::{Context, Result, bail, ensure};
use sha2::{Digest, Sha256};
use std::{path::Path, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    time::timeout,
};

#[cfg(target_os = "macos")]
mod vz;
#[cfg(target_os = "macos")]
pub const NAME: &str = "vz";
#[cfg(not(target_os = "macos"))]
pub const NAME: &str = "firecracker";

#[derive(Clone)]
pub struct Catalog {
    pub id: String,
    pub agents: Vec<String>,
}

impl Catalog {
    fn parse(line: &str) -> Result<Self> {
        let (digest, names) = line.split_once(' ').unwrap_or((line, "opencode"));
        ensure!(hex(digest, 64), "Sai digest image");
        let mut agents = Vec::new();
        for name in names.split(',') {
            ensure!(
                super::model::supported(name) && !agents.iter().any(|s| s == name),
                "Sai danh sách agent"
            );
            agents.push(name.to_owned());
        }
        Ok(Self {
            id: digest.into(),
            agents,
        })
    }
}

pub struct Backend {
    workspace: String,
    probe: tokio::sync::Mutex<Option<(std::time::Instant, Catalog)>>,
}

pub(crate) struct Machine {
    #[cfg(not(target_os = "macos"))]
    identity: String,
    #[cfg(target_os = "macos")]
    lease: vz::Helper,
    #[cfg(not(target_os = "macos"))]
    lease: UnixStream,
}

fn hex(value: &str, len: usize) -> bool {
    value.len() == len
        && value
            .bytes()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

impl Backend {
    pub fn new(data: &Path) -> Self {
        let path = data.canonicalize().unwrap_or_else(|_| data.to_owned());
        Self {
            probe: tokio::sync::Mutex::new(None),
            workspace: Sha256::digest(path.as_os_str().as_encoded_bytes())
                .iter()
                .map(|byte| format!("{byte:02x}"))
                .collect(),
        }
    }

    fn key(&self, id: &str) -> Result<String> {
        ensure!(hex(id, 32), "Mã VM không hợp lệ");
        Ok(format!("{} {id}", self.workspace))
    }

    pub async fn probe(&self) -> Result<Catalog> {
        ensure!(
            cfg!(any(
                all(target_os = "macos", target_arch = "aarch64"),
                all(target_os = "linux", target_arch = "x86_64")
            )),
            "MicroVM cần Linux x86_64 hoặc Mac Apple Silicon"
        );
        // Coalesce simultaneous UI polls. START always verifies all signed
        // bytes again, including when resuming a non-active image.
        let mut cache = self.probe.lock().await;
        if let Some((verified, id)) = cache.as_ref()
            && verified.elapsed() < Duration::from_secs(3)
        {
            return Ok(id.clone());
        }
        // Older helpers only know PROBE and only support OpenCode.
        let catalog = match request("CATALOG").await {
            Ok(line) => Catalog::parse(&line)?,
            Err(_) => Catalog::parse(&request("PROBE").await?)?,
        };
        *cache = Some((std::time::Instant::now(), catalog.clone()));
        Ok(catalog)
    }

    pub(crate) async fn start(&self, id: &str, generation: u64, image_id: &str) -> Result<Machine> {
        ensure!(
            generation > 0 && hex(image_id, 64),
            "Sai thế hệ hoặc digest"
        );
        let identity = format!("{} {generation}", self.key(id)?);
        let command = format!("START {identity} {image_id}");
        #[cfg(target_os = "macos")]
        let lease = vz::Helper::start(&command).await?;
        #[cfg(not(target_os = "macos"))]
        let lease = exchange(&command).await?.0;
        Ok(Machine {
            #[cfg(not(target_os = "macos"))]
            identity,
            lease,
        })
    }

    pub async fn recover(&self, id: &str) -> Result<()> {
        request(&format!("RECOVER {}", self.key(id)?)).await?;
        Ok(())
    }

    pub async fn destroy(&self, id: &str) -> Result<()> {
        request(&format!("DESTROY {}", self.key(id)?)).await?;
        Ok(())
    }
}

impl Machine {
    pub async fn connect(&self, port: u32) -> Result<UnixStream> {
        ensure!((5000..=5004).contains(&port), "Cổng VM không hợp lệ");
        #[cfg(target_os = "macos")]
        return self.lease.connect(port).await;
        #[cfg(not(target_os = "macos"))]
        {
            let command = format!("CONNECT {} {port}", self.identity);
            let socket = launcher().await?;
            let (socket, _) =
                timeout(Duration::from_secs(3), handshake(socket, &command)).await??;
            Ok(socket)
        }
    }

    pub async fn stop(&mut self) -> Result<()> {
        #[cfg(target_os = "macos")]
        return self.lease.stop().await;
        #[cfg(not(target_os = "macos"))]
        timeout(Duration::from_secs(5), async {
            self.lease.write_all(b"!").await?;
            reply(&mut self.lease).await
        })
        .await??;
        #[cfg(not(target_os = "macos"))]
        Ok(())
    }
}

async fn request(command: &str) -> Result<String> {
    #[cfg(target_os = "macos")]
    return vz::request(command).await;
    #[cfg(not(target_os = "macos"))]
    Ok(exchange(command).await?.1)
}

#[cfg(all(feature = "test-support", not(target_os = "macos")))]
static TEST_SOCKET: std::sync::OnceLock<std::path::PathBuf> = std::sync::OnceLock::new();

#[cfg(all(feature = "test-support", not(target_os = "macos")))]
impl Backend {
    /// Use a fixture socket in an isolated test process, never in a live client.
    pub fn set_test_socket(path: std::path::PathBuf) {
        let _ = TEST_SOCKET.set(path);
    }
}

#[cfg(not(target_os = "macos"))]
async fn launcher() -> Result<UnixStream> {
    #[cfg(feature = "test-support")]
    if let Some(socket) = TEST_SOCKET.get() {
        return Ok(UnixStream::connect(socket).await?);
    }
    let socket = timeout(
        Duration::from_secs(2),
        UnixStream::connect("/run/hub-sandbox/launcher.sock"),
    )
    .await?
    .context("Cần cài và cấp quyền cho dịch vụ hub-sandbox")?;
    ensure!(
        socket.peer_cred()?.uid() == 0,
        "Launcher chưa được xác thực"
    );
    Ok(socket)
}

#[cfg(not(target_os = "macos"))]
async fn exchange(command: &str) -> Result<(UnixStream, String)> {
    timeout(
        Duration::from_secs(20),
        handshake(launcher().await?, command),
    )
    .await?
}

#[cfg(not(target_os = "macos"))]
async fn handshake(mut socket: UnixStream, command: &str) -> Result<(UnixStream, String)> {
    socket
        .write_all(format!("HUB1 {command}\n").as_bytes())
        .await?;
    let value = reply(&mut socket).await?;
    Ok((socket, value))
}

// Never read ahead into the guest stream, even when its first frame arrives
// in the same write as the launcher's acknowledgement.
async fn reply(stream: &mut (impl AsyncRead + Unpin)) -> Result<String> {
    let mut line = Vec::new();
    loop {
        let b = stream
            .read_u8()
            .await
            .context("Mất kết nối helper MicroVM")?;
        if b == b'\n' {
            break;
        }
        ensure!(line.len() < 96, "Phản hồi helper quá dài");
        line.push(b);
    }
    let text = std::str::from_utf8(&line)?;
    match text {
        "OK" => Ok(String::new()),
        "ERR kvm" => bail!("Kiểm tra KVM và quyền truy cập /dev/kvm của launcher"),
        "ERR cgroup" => bail!("Cần cgroup v2 có CPU, memory và pids cho launcher"),
        "ERR binary" => bail!("Cài đúng cặp Firecracker musl và jailer đã ký"),
        "ERR image" => bail!("Cài lại image đã ký đúng digest, kiến trúc và phiên bản"),
        "ERR missing" => {
            bail!("Chưa cài đủ image MicroVM. Cần kernel, rootfs, đĩa mẫu và manifest đã ký")
        }
        "ERR disk" => bail!(
            "Kiểm tra dung lượng và đĩa VM. Nếu lần tạo đầu lỗi trước khi có đĩa, hãy xoá phiên và tạo lại"
        ),
        "ERR busy" => bail!("VM vẫn đang chạy hoặc chưa thu hồi xong"),
        "ERR entitlement" => bail!("Cài helper đã ký với com.apple.security.virtualization"),
        "ERR unsupported" => bail!("Máy không hỗ trợ Virtualization.framework"),
        "ERR config" => bail!("Kiểm tra cấu hình và giới hạn tài nguyên máy ảo"),
        s if s.starts_with("OK ") => Ok(s[3..].to_owned()),
        _ => bail!("Helper MicroVM từ chối yêu cầu"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn signed_catalog_supports_old_images_and_only_known_agents() {
        let id = "b".repeat(64);
        assert_eq!(Catalog::parse(&id).unwrap().agents, ["opencode"]);
        let response = format!("OK {id} opencode,claude,codex,agy\n");
        let line = reply(&mut response.as_bytes()).await.unwrap();
        assert_eq!(
            Catalog::parse(&line).unwrap().agents,
            ["opencode", "claude", "codex", "agy"]
        );
        for names in ["", "shell", "opencode,opencode", "codex,unknown"] {
            assert!(Catalog::parse(&format!("{id} {names}")).is_err());
        }
    }

    #[tokio::test]
    async fn port_ack_preserves_guest_bytes_and_does_not_echo_untrusted_errors() {
        let mut data = &b"OK\n\xfe\xfd"[..];
        assert_eq!(reply(&mut data).await.unwrap(), "");
        assert_eq!(data, b"\xfe\xfd");
        let error = reply(&mut &b"ERR token\n"[..]).await.unwrap_err();
        assert!(!error.to_string().contains("token"));
        assert!(reply(&mut &[b'a'; 100][..]).await.is_err());
    }

    #[tokio::test]
    async fn paths_and_newlines_never_reach_the_helper() {
        let backend = Backend::new(Path::new("."));
        assert!(backend.destroy("../data").await.is_err());
        assert!(backend.start(&"f".repeat(32), 1, "\n").await.is_err());
        assert!(
            backend
                .start(&"f".repeat(32), 0, &"0".repeat(64))
                .await
                .is_err()
        );
    }
}
