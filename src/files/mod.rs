//! One pinned project and one handle table per guest boot. One request in flight
//! per stream. A broken frame closes the channel, including after a lost write ACK.
mod path;
#[cfg(test)]
mod tests;

use anyhow::ensure;
use base64::{Engine, engine::general_purpose::STANDARD};
pub use path::Project;
use serde::Deserialize;
use serde_json::{Value, json};
use std::{
    collections::HashMap,
    fs::File,
    io,
    os::unix::fs::{FileExt, MetadataExt},
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    time::timeout,
};

const FRAME: usize = 2 << 20;
const BLOCK: usize = 128 << 10;
const MAX_FILE: u64 = 128 << 20;
const TIMEOUT: Duration = Duration::from_secs(15);

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Request {
    op: String,
    path: String,
    to: String,
    handle: u64,
    writable: bool,
    exclusive: bool,
    mode: u32,
    offset: u64,
    size: u64,
    data: String,
}

struct Handle {
    file: File,
    path: String,
    writable: bool,
}

struct Broker {
    project: Project,
    readonly: bool,
    handles: HashMap<u64, Handle>,
    next: u64,
    remaining: u64,
    creates: u32,
}

fn error(code: i32) -> io::Error {
    io::Error::from_raw_os_error(code)
}

// Linux wire values. Don't forward a Darwin errno or an error revealing a host path.
fn errno(err: &io::Error) -> i32 {
    match err.raw_os_error() {
        Some(libc::EPERM) => 1,
        Some(libc::ENOENT) => 2,
        Some(libc::EBADF) => 9,
        Some(libc::ELOOP | libc::EACCES | libc::EXDEV) => 13,
        Some(libc::EEXIST) => 17,
        Some(libc::ENOTDIR) => 20,
        Some(libc::EISDIR) => 21,
        Some(libc::EINVAL) => 22,
        Some(libc::EMFILE) => 24,
        Some(libc::EFBIG) => 27,
        Some(libc::ENOSPC | libc::EDQUOT) => 28,
        Some(libc::EROFS) => 30,
        Some(libc::ENAMETOOLONG) => 36,
        Some(libc::ENOTEMPTY) => 39,
        Some(libc::EOVERFLOW) => 75,
        Some(libc::ESTALE) => 116,
        _ => 5,
    }
}

fn attr(file: &File) -> io::Result<Value> {
    let meta = file.metadata()?;
    Ok(
        json!({"ino": meta.ino(), "mode":meta.mode() & 0o170777, "size":meta.len(),
        "mtime":meta.mtime().max(0), "nsec":meta.mtime_nsec().max(0)}),
    )
}

impl Broker {
    fn new(project: Project, readonly: bool) -> Self {
        Self {
            project,
            readonly,
            handles: HashMap::new(),
            next: 0,
            remaining: 512 << 20,
            creates: 8192,
        }
    }

    fn handle(&self, id: u64, write: bool) -> io::Result<&File> {
        let h = self.handles.get(&id).ok_or_else(|| error(libc::EBADF))?;
        if write && !h.writable {
            return Err(error(libc::EBADF));
        }
        // A descriptor remains usable after rename, hardlink and chmod. Revoke
        // it if its name disappeared, changed identity or no longer passes policy.
        let meta = h.file.metadata()?;
        if !path::safe(&meta) || self.project.file(&h.path)?.metadata()?.ino() != meta.ino() {
            return Err(error(libc::ESTALE));
        }
        Ok(&h.file)
    }

    fn directory(&self, path: &str) -> io::Result<Value> {
        let dir = self.project.file(path)?;
        let mut entries = vec![];
        let mut bytes = 0;
        for (index, entry) in path::list(&dir)?.enumerate() {
            if index >= 20_000 {
                return Err(error(libc::EOVERFLOW));
            }
            let Ok(name) = entry?.file_name().into_string() else {
                continue;
            };
            if !path::visible(&name) {
                continue;
            }
            let child = if path.is_empty() {
                name.clone()
            } else {
                format!("{path}/{name}")
            };
            let Ok(file) = self.project.file(&child) else {
                continue;
            };
            let meta = file.metadata()?;
            bytes += name.len() * 2 + 80;
            if bytes > FRAME - 128 {
                return Err(error(libc::EOVERFLOW));
            }
            entries.push(json!({"name":name, "ino":meta.ino(), "mode":meta.mode() & 0o170000}));
        }
        Ok(json!({"entries":entries}))
    }

    fn check_write(&self, bytes: u64) -> io::Result<()> {
        if self.remaining < bytes || !self.project.has_space(bytes)? {
            return Err(error(libc::ENOSPC));
        }
        Ok(())
    }

    fn request(&mut self, r: Request) -> io::Result<Value> {
        if self.readonly
            && (r.writable
                || !matches!(
                    r.op.as_str(),
                    "stat" | "list" | "open" | "read" | "sync" | "close"
                ))
        {
            return Err(error(libc::EROFS));
        }
        if matches!(r.op.as_str(), "create" | "mkdir") {
            if r.mode & !0o777 != 0 {
                return Err(error(libc::EPERM));
            }
            if self.creates == 0 {
                return Err(error(libc::ENOSPC));
            }
            self.check_write(0)?;
            self.creates -= 1;
        }
        match r.op.as_str() {
            "stat" if r.handle != 0 => attr(self.handle(r.handle, false)?),
            "stat" => match self.project.file(&r.path) {
                Ok(f) => attr(&f),
                Err(e) if errno(&e) == 13 => Err(error(libc::ENOENT)),
                Err(e) => Err(e),
            },
            "list" => self.directory(&r.path),
            "mkdir" => {
                Ok(json!({"attr":attr(&self.project.leaf(&r.path)?.mkdir(r.mode | 0o700)?)?}))
            }
            "open" | "create" => {
                if self.handles.len() >= 256 {
                    return Err(error(libc::EMFILE));
                }
                let leaf = self.project.leaf(&r.path)?;
                let file = if r.op == "create" {
                    leaf.create(r.mode | 0o600)?
                } else {
                    leaf.open(r.writable)?
                };
                if !file.metadata()?.is_file() {
                    return Err(error(libc::EISDIR));
                }
                let attr = attr(&file)?;
                self.next += 1;
                self.handles.insert(
                    self.next,
                    Handle {
                        file,
                        path: r.path,
                        writable: r.writable,
                    },
                );
                Ok(json!({"handle":self.next,"attr":attr}))
            }
            "read" => {
                if r.size > BLOCK as u64 || r.offset > i64::MAX as u64 {
                    return Err(error(libc::EINVAL));
                }
                let mut bytes = vec![0; r.size as usize];
                let n = self
                    .handle(r.handle, false)?
                    .read_at(&mut bytes, r.offset)?;
                Ok(json!({"data":STANDARD.encode(&bytes[..n])}))
            }
            "write" => {
                let data = STANDARD.decode(r.data).map_err(|_| error(libc::EINVAL))?;
                if data.len() > BLOCK || r.offset.saturating_add(data.len() as u64) > MAX_FILE {
                    return Err(error(libc::EFBIG));
                }
                self.check_write(data.len() as u64)?;
                let n = self.handle(r.handle, true)?.write_at(&data, r.offset)?;
                self.remaining -= n as u64;
                Ok(json!({"n":n}))
            }
            "truncate" => {
                if r.size > MAX_FILE {
                    return Err(error(libc::EFBIG));
                }
                let opened;
                let file = if r.handle == 0 {
                    opened = self.project.leaf(&r.path)?.open(true)?;
                    &opened
                } else {
                    self.handle(r.handle, true)?
                };
                let added = r.size.saturating_sub(file.metadata()?.len());
                if added > 0 {
                    self.check_write(added)?;
                }
                file.set_len(r.size)?;
                let result = attr(file)?;
                self.remaining -= added;
                Ok(result)
            }
            "sync" => {
                self.handle(r.handle, false)?.sync_all()?;
                Ok(json!({}))
            }
            "close" => {
                self.handles
                    .remove(&r.handle)
                    .ok_or_else(|| error(libc::EBADF))?;
                Ok(json!({}))
            }
            "unlink" | "rmdir" => {
                self.project.leaf(&r.path)?.remove(r.op == "rmdir")?;
                Ok(json!({}))
            }
            "rename" => {
                self.project
                    .leaf(&r.path)?
                    .rename(&self.project.leaf(&r.to)?, r.exclusive)?;
                for h in self.handles.values_mut() {
                    if h.path == r.path
                        || h.path
                            .strip_prefix(&r.path)
                            .is_some_and(|tail| tail.starts_with('/'))
                    {
                        h.path.replace_range(..r.path.len(), &r.to);
                    }
                }
                Ok(json!({}))
            }
            _ => Err(error(libc::EINVAL)),
        }
    }
}

impl Project {
    pub async fn serve(self, mut stream: UnixStream, readonly: bool) -> anyhow::Result<()> {
        let mut broker = Broker::new(self, readonly);
        loop {
            // An idle workspace is fine. A partially received frame is bounded.
            let first = stream.read_u8().await?;
            let request = timeout(TIMEOUT, async {
                let mut header = [first; 4];
                stream.read_exact(&mut header[1..]).await?;
                let len = u32::from_be_bytes(header) as usize;
                ensure!((1..=FRAME).contains(&len), "invalid file request length");
                let mut frame = vec![0; len];
                stream.read_exact(&mut frame).await?;
                anyhow::Ok(serde_json::from_slice::<Request>(&frame)?)
            })
            .await??;
            // No detached worker retaining file access after the stream is dropped.
            let bytes = tokio::task::block_in_place(|| {
                broker.project.verify()?;
                let result = broker
                    .request(request)
                    .unwrap_or_else(|e| json!({"errno":errno(&e)}));
                anyhow::Ok(serde_json::to_vec(&result)?)
            })?;
            ensure!(bytes.len() <= FRAME, "file response too large");
            timeout(TIMEOUT, async {
                stream.write_u32(bytes.len() as u32).await?;
                stream.write_all(&bytes).await
            })
            .await??;
        }
    }
}
