//! Input frames are length-prefixed. Output is an unmodified PTY byte stream.
use anyhow::{Result, ensure};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    sync::OwnedSemaphorePermit,
};

pub struct Terminal {
    socket: UnixStream,
    readonly: bool,
    _permit: OwnedSemaphorePermit,
}

impl Terminal {
    pub(crate) async fn open(
        mut socket: UnixStream,
        readonly: bool,
        permit: OwnedSemaphorePermit,
    ) -> Result<Self> {
        socket.write_u8(u8::from(readonly)).await?;
        Ok(Self {
            socket,
            readonly,
            _permit: permit,
        })
    }

    pub async fn read(&mut self, output: &mut [u8]) -> std::io::Result<usize> {
        self.socket.read(output).await
    }

    pub async fn input(&mut self, data: &[u8]) -> Result<()> {
        ensure!(
            !self.readonly && (1..=128 * 1024).contains(&data.len()),
            "invalid terminal input"
        );
        self.socket.write_u32(data.len() as u32 + 1).await?;
        self.socket.write_u8(0).await?;
        self.socket.write_all(data).await?;
        Ok(())
    }

    pub async fn resize(&mut self, cols: u16, rows: u16) -> Result<()> {
        ensure!(
            !self.readonly && (1..=1000).contains(&cols) && (1..=1000).contains(&rows),
            "invalid terminal size"
        );
        self.socket.write_u32(5).await?;
        self.socket.write_u8(1).await?;
        self.socket.write_u16(cols).await?;
        self.socket.write_u16(rows).await?;
        Ok(())
    }
}
