//! Each VZ helper is a direct child, with no named sockets. Transfer one
//! connected socket to it for each guest stream over its private stdin.
use super::*;
use std::{
    mem::size_of,
    os::unix::{fs::MetadataExt, io::AsRawFd, net::UnixStream as Local},
    process::Stdio,
};
use tokio::process::{Child, Command};

const PROGRAM: &str = "/Library/WorkspaceHubSandbox/hub-vz";

pub(super) struct Helper {
    lease: UnixStream,
    child: Child,
}

impl Helper {
    async fn launch(command: &str) -> Result<(Self, String)> {
        for path in ["/Library/WorkspaceHubSandbox", PROGRAM] {
            let stat = tokio::fs::symlink_metadata(path)
                .await
                .context("Cài helper hub-vz đã ký")?;
            ensure!(
                stat.uid() == 0 && stat.mode() & 0o022 == 0 && !stat.is_symlink(),
                "Kiểm tra quyền cài đặt hub-vz"
            );
        }
        let (local, remote) = Local::pair()?;
        local.set_nonblocking(true)?;
        let mut child = Command::new(PROGRAM)
            .env_clear()
            .current_dir("/")
            .arg(format!("HUB1 {command}"))
            .stdin(Stdio::from(std::os::fd::OwnedFd::from(remote)))
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .process_group(0)
            .kill_on_drop(true)
            .spawn()
            .context("Kiểm tra chữ ký helper hub-vz")?;
        let lease = UnixStream::from_std(local)?;
        let mut output = child.stdout.take().context("Thiếu kênh hub-vz")?;
        let value = timeout(Duration::from_secs(20), reply(&mut output)).await??;
        Ok((Self { lease, child }, value))
    }

    pub(super) async fn start(command: &str) -> Result<Self> {
        Ok(Self::launch(command).await?.0)
    }

    pub(super) async fn connect(&self, port: u32) -> Result<UnixStream> {
        let (local, remote) = Local::pair()?;
        local.set_nonblocking(true)?;
        let mut stream = UnixStream::from_std(local)?;
        self.transfer(remote, port)?;
        timeout(Duration::from_secs(3), reply(&mut stream)).await??;
        Ok(stream)
    }

    fn transfer(&self, remote: Local, port: u32) -> Result<()> {
        let mut tag = (port - 5000) as u8;
        let mut data = libc::iovec {
            iov_base: std::ptr::from_mut(&mut tag).cast(),
            iov_len: 1,
        };
        let fd = remote.as_raw_fd();
        let size = size_of::<libc::c_int>() as u32;
        let mut control = [0u64; 4];
        // SAFETY: msghdr is a C record whose zeroed pointers and lengths are
        // valid. control has cmsghdr alignment and space for one descriptor.
        // Both buffers and the two sockets outlive the synchronous sendmsg.
        let sent = unsafe {
            let mut msg: libc::msghdr = std::mem::zeroed();
            msg.msg_iov = &mut data;
            msg.msg_iovlen = 1;
            msg.msg_control = control.as_mut_ptr().cast();
            msg.msg_controllen = libc::CMSG_SPACE(size);
            let h = msg.msg_control.cast::<libc::cmsghdr>();
            (*h).cmsg_len = libc::CMSG_LEN(size);
            (*h).cmsg_level = libc::SOL_SOCKET;
            (*h).cmsg_type = libc::SCM_RIGHTS;
            libc::CMSG_DATA(h).cast::<libc::c_int>().write_unaligned(fd);
            libc::sendmsg(self.lease.as_raw_fd(), &msg, 0)
        };
        ensure!(sent == 1, "Không thể mở kênh hub-vz");
        Ok(())
    }

    pub(super) async fn stop(&mut self) -> Result<()> {
        let _ = self.lease.shutdown().await;
        if timeout(Duration::from_secs(4), self.child.wait())
            .await
            .is_err()
        {
            self.child.kill().await?;
        }
        self.child.wait().await?;
        Ok(())
    }
}

pub(super) async fn request(command: &str) -> Result<String> {
    let (mut helper, value) = Helper::launch(command).await?;
    ensure!(
        timeout(Duration::from_secs(3), helper.child.wait())
            .await??
            .success(),
        "Lỗi hub-vz"
    );
    Ok(value)
}
