//! Relative filesystem operations. Only the host chooses the initial directory.
use std::{
    ffi::{CStr, CString},
    fs::{File, Metadata},
    io,
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::{MetadataExt, OpenOptionsExt},
    },
    path::{Path, PathBuf},
};

use anyhow::ensure;

fn denied() -> io::Error {
    io::Error::from_raw_os_error(libc::EACCES)
}

pub(super) fn visible(name: &str) -> bool {
    let lower = name.to_lowercase();
    !name.is_empty()
        && name.len() <= 255
        && !name.starts_with('.')
        && !name.chars().any(|c| {
            c.is_control() || matches!(c, '/' | '\\' | ':' | '\u{200b}'..='\u{200f}' | '\u{feff}')
        })
        && !matches!(
            lower.as_str(),
            "rclone.conf"
                | "credentials"
                | "credentials.json"
                | "id_rsa"
                | "id_ed25519"
                | "node_modules"
                | "target"
                | "opencode.json"
                | "opencode.jsonc"
                | "id_dsa"
                | "id_ecdsa"
                | "id_ecdsa_sk"
                | "id_ed25519_sk"
        )
        && ![
            ".pem",
            ".key",
            ".pfx",
            ".p12",
            ".pkcs12",
            ".jks",
            ".keystore",
        ]
        .iter()
        .any(|extension| lower.ends_with(extension))
}

fn valid(path: &str) -> bool {
    path.len() <= 4096 && path.split('/').all(visible)
}

fn checked(rc: libc::c_int) -> io::Result<()> {
    if rc < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}

#[cfg(target_os = "linux")]
fn open_at(parent: &File, name: &CStr, flags: i32, mode: u32) -> io::Result<File> {
    // SAFETY: open_how consists of unsigned integers. Zero also clears reserved flags.
    let mut how = unsafe { std::mem::zeroed::<libc::open_how>() };
    how.flags = flags as u64;
    how.mode = mode as u64;
    how.resolve = libc::RESOLVE_BENEATH | libc::RESOLVE_NO_SYMLINKS | libc::RESOLVE_NO_XDEV;
    // SAFETY: the borrowed descriptor and both pointers remain live through openat2.
    let fd = unsafe {
        libc::syscall(
            libc::SYS_openat2,
            parent.as_raw_fd(),
            name.as_ptr(),
            &how,
            size_of_val(&how),
        )
    } as i32;
    checked(fd)?;
    // SAFETY: the successful open returned a new owned descriptor.
    Ok(unsafe { File::from_raw_fd(fd) })
}

#[cfg(target_os = "macos")]
fn open_at(parent: &File, name: &CStr, flags: i32, mode: u32) -> io::Result<File> {
    // SAFETY: name is a single NUL-terminated component and parent stays open.
    let fd = unsafe { libc::openat(parent.as_raw_fd(), name.as_ptr(), flags, mode) };
    checked(fd)?;
    // SAFETY: the successful open returned a new owned descriptor.
    let file = unsafe { File::from_raw_fd(fd) };
    let mut path = [0u8; libc::PATH_MAX as usize];
    // SAFETY: F_GETPATH writes at most PATH_MAX bytes to the supplied buffer.
    checked(unsafe { libc::fcntl(fd, libc::F_GETPATH, path.as_mut_ptr()) })?;
    let path = CStr::from_bytes_until_nul(&path).map_err(|_| denied())?;
    // APFS can resolve differently cased or normalized spellings of hidden paths.
    if path.to_bytes().rsplit(|b| *b == b'/').next() != Some(name.to_bytes()) {
        return Err(denied());
    }
    Ok(file)
}

fn child(parent: &File, name: &CStr, flags: i32, mode: u32) -> io::Result<File> {
    if flags & libc::O_CREAT == 0 {
        // Avoid opening devices and FIFOs even while enumerating. Recheck on
        // the descriptor before the first read, truncate or write.
        let mut stat = std::mem::MaybeUninit::uninit();
        // SAFETY: valid descriptor, C string and a writable stat-sized allocation.
        checked(unsafe {
            libc::fstatat(
                parent.as_raw_fd(),
                name.as_ptr(),
                stat.as_mut_ptr(),
                libc::AT_SYMLINK_NOFOLLOW,
            )
        })?;
        // SAFETY: fstatat succeeded above.
        let stat = unsafe { stat.assume_init() };
        if !matches!(stat.st_mode & libc::S_IFMT, libc::S_IFREG | libc::S_IFDIR) {
            return Err(denied());
        }
    }
    let fd = open_at(
        parent,
        name,
        flags | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK | libc::O_NOCTTY,
        mode,
    )?;
    let meta = fd.metadata()?;
    if meta.dev() != parent.metadata()?.dev() || !safe(&meta) {
        return Err(denied());
    }
    Ok(fd)
}

pub(super) fn safe(meta: &Metadata) -> bool {
    meta.is_dir() || (meta.is_file() && meta.nlink() == 1 && meta.mode() & 0o6000 == 0)
}

fn descend(mut dir: File, path: &str) -> io::Result<File> {
    for name in path.split('/') {
        let name = CString::new(name)?;
        dir = child(&dir, &name, libc::O_DIRECTORY | libc::O_RDONLY, 0)?;
    }
    Ok(dir)
}

fn canonical(path: &Path) -> io::Result<PathBuf> {
    match path.canonicalize() {
        Err(e) if e.kind() == io::ErrorKind::NotFound => {
            let parent = path.parent().ok_or_else(denied)?;
            Ok(canonical(parent)?.join(path.file_name().ok_or_else(denied)?))
        }
        other => other,
    }
}

fn root(base: &Path, dir: &str) -> io::Result<File> {
    let base = File::options()
        .read(true)
        .custom_flags(libc::O_DIRECTORY | libc::O_NOFOLLOW)
        .open(base)?;
    descend(base, dir)
}

pub struct Project {
    base: PathBuf,
    dir: String,
    pinned: File,
    id: String,
}

fn id(meta: &Metadata) -> String {
    format!("{}:{}", meta.dev(), meta.ino())
}

impl Project {
    pub fn open(root_dir: &Path, data: &Path, global: &Path, dir: &str) -> anyhow::Result<Self> {
        ensure!(valid(dir), "Thư mục dự án không hợp lệ");
        let base = root_dir.canonicalize()?;
        let pinned = root(&base, dir)?;
        let selected = base.join(dir).canonicalize()?;
        let key = id(&pinned.metadata()?);
        ensure!(
            selected.starts_with(&base) && selected != base && id(&selected.metadata()?) == key,
            "Thư mục dự án đã thay đổi"
        );
        for secret in [data, global] {
            let secret = canonical(secret)?;
            ensure!(
                !selected.starts_with(&secret) && !secret.starts_with(&selected),
                "Không thể chia sẻ thư mục dữ liệu riêng"
            );
        }
        Ok(Self {
            base,
            dir: dir.into(),
            id: key,
            pinned,
        })
    }

    pub fn identity(&self) -> String {
        self.id.clone()
    }

    pub(super) fn verify(&self) -> io::Result<()> {
        if id(&root(&self.base, &self.dir)?.metadata()?) != self.id {
            return Err(denied());
        }
        Ok(())
    }

    pub(super) fn leaf(&self, path: &str) -> io::Result<Leaf> {
        if !valid(path) {
            return Err(denied());
        }
        let parent = self.pinned.try_clone()?;
        let (parent, name) = match path.rsplit_once('/') {
            Some((dir, name)) => (descend(parent, dir)?, name),
            None => (parent, path),
        };
        Ok(Leaf {
            parent,
            name: CString::new(name)?,
        })
    }

    pub(super) fn file(&self, path: &str) -> io::Result<File> {
        if path.is_empty() {
            return self.pinned.try_clone();
        }
        self.leaf(path)?.open(false)
    }

    pub(super) fn has_space(&self, bytes: u64) -> io::Result<bool> {
        let mut stat = std::mem::MaybeUninit::uninit();
        // SAFETY: pinned is live and stat points to enough storage for statvfs.
        checked(unsafe { libc::fstatvfs(self.pinned.as_raw_fd(), stat.as_mut_ptr()) })?;
        // SAFETY: fstatvfs succeeded.
        let stat = unsafe { stat.assume_init() };
        let free = u128::from(stat.f_bavail) * u128::from(stat.f_frsize);
        Ok(free >= u128::from(bytes) + (512 << 20))
    }
}

pub(super) struct Leaf {
    parent: File,
    name: CString,
}

impl Leaf {
    pub(super) fn open(&self, writable: bool) -> io::Result<File> {
        child(
            &self.parent,
            &self.name,
            if writable {
                libc::O_RDWR
            } else {
                libc::O_RDONLY
            },
            0,
        )
    }

    pub(super) fn create(&self, mode: u32) -> io::Result<File> {
        child(
            &self.parent,
            &self.name,
            libc::O_CREAT | libc::O_EXCL | libc::O_RDWR,
            mode,
        )
    }

    pub(super) fn mkdir(&self, mode: u32) -> io::Result<File> {
        // SAFETY: the parent fd and validated, NUL-terminated basename are live.
        checked(unsafe { libc::mkdirat(self.parent.as_raw_fd(), self.name.as_ptr(), mode as _) })?;
        self.open(false)
    }

    pub(super) fn remove(&self, dir: bool) -> io::Result<()> {
        let _held = self.open(false)?;
        // SAFETY: the parent fd and validated, NUL-terminated basename are live.
        checked(unsafe {
            libc::unlinkat(
                self.parent.as_raw_fd(),
                self.name.as_ptr(),
                if dir { libc::AT_REMOVEDIR } else { 0 },
            )
        })
    }

    pub(super) fn rename(&self, to: &Self, exclusive: bool) -> io::Result<()> {
        let _held = self.open(false)?;
        let _dest = match to.open(false) {
            Ok(_) if exclusive => return Err(io::Error::from_raw_os_error(libc::EEXIST)),
            Ok(file) => Some(file),
            Err(e) if e.kind() == io::ErrorKind::NotFound => None,
            Err(e) => return Err(e),
        };
        let (fromdir, from, todir, dest) = (
            self.parent.as_raw_fd(),
            self.name.as_ptr(),
            to.parent.as_raw_fd(),
            to.name.as_ptr(),
        );
        // SAFETY: both parent fds and validated basenames live through the call.
        unsafe {
            if exclusive {
                #[cfg(target_os = "linux")]
                return checked(libc::renameat2(
                    fromdir,
                    from,
                    todir,
                    dest,
                    libc::RENAME_NOREPLACE,
                ));
                #[cfg(target_os = "macos")]
                return checked(libc::renameatx_np(
                    fromdir,
                    from,
                    todir,
                    dest,
                    libc::RENAME_EXCL,
                ));
            }
            checked(libc::renameat(fromdir, from, todir, dest))
        }
    }
}

pub(super) fn list(dir: &File) -> io::Result<std::fs::ReadDir> {
    #[cfg(target_os = "linux")]
    let path = format!("/proc/self/fd/{}", dir.as_raw_fd());
    #[cfg(target_os = "macos")]
    let path = {
        let meta = dir.metadata()?;
        let path = format!("/.vol/{}/{}", meta.dev(), meta.ino());
        if id(&std::fs::symlink_metadata(&path)?) != id(&meta) {
            return Err(denied());
        }
        path
    };
    std::fs::read_dir(path)
}
