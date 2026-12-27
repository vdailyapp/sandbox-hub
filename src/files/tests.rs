use super::*;
use std::{fs, os::unix::fs::symlink, path::PathBuf};

struct Fixture(PathBuf);

impl Fixture {
    fn new() -> Self {
        let path = std::env::temp_dir().join(format!("vm-files-{}", rand::random::<u64>()));
        fs::create_dir_all(path.join("repo")).unwrap();
        fs::create_dir(path.join("private")).unwrap();
        fs::create_dir(path.join("global")).unwrap();
        Self(path)
    }

    fn open(&self, dir: &str) -> anyhow::Result<Project> {
        Project::open(
            &self.0,
            &self.0.join("private"),
            &self.0.join("global"),
            dir,
        )
    }
}

impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn req(input: Value) -> Request {
    serde_json::from_value(input).unwrap()
}

#[test]
fn rejects_invalid_and_replaced_projects() {
    let f = Fixture::new();
    let dir = f.0.join("repo");
    symlink(&dir, f.0.join("alias")).unwrap();
    fs::create_dir_all(f.0.join("private/nested")).unwrap();
    fs::create_dir_all(dir.join("data")).unwrap();
    for path in [
        "",
        "/",
        "../repo",
        "repo/.",
        "repo/",
        "alias",
        "private/nested",
        "global",
    ] {
        assert!(f.open(path).is_err(), "{path}");
    }
    assert!(Project::open(&f.0, &dir.join("data"), &f.0.join("global"), "repo").is_err());
    let held = f.open("repo").unwrap();
    fs::rename(&dir, f.0.join("old")).unwrap();
    fs::create_dir(&dir).unwrap();
    assert!(held.verify().is_err());
    assert_ne!(held.identity(), f.open("repo").unwrap().identity());
}

#[test]
fn hides_links_secrets_and_caches_at_every_depth() {
    let f = Fixture::new();
    let dir = f.0.join("repo");
    fs::create_dir(dir.join("nested")).unwrap();
    fs::write(dir.join("a"), "file").unwrap();
    fs::write(f.0.join("private/secret"), "secret").unwrap();
    fs::hard_link(f.0.join("private/secret"), dir.join("hard")).unwrap();
    symlink(f.0.join("private"), dir.join("symlink")).unwrap();
    symlink(f.0.join("private/secret"), dir.join("leaf")).unwrap();
    let _socket = std::os::unix::net::UnixListener::bind(dir.join("socket")).unwrap();
    for name in [
        ".env",
        "Credentials.json",
        "server.KEY",
        "opencode.jsonc",
        "target",
        "node_modules",
    ] {
        fs::write(dir.join(name), "x").unwrap();
        fs::write(dir.join("nested").join(name), "x").unwrap();
    }
    let mut b = Broker::new(f.open("repo").unwrap(), false);
    let root = b.directory("").unwrap();
    assert_eq!(root["entries"].as_array().unwrap().len(), 2);
    assert_eq!(b.directory("nested").unwrap()["entries"], json!([]));
    for path in [
        "leaf",
        "symlink/secret",
        "hard",
        "socket",
        "nested/.env",
        "target/file",
        "Credentials.json",
        "../private/secret",
        "a//b",
        "/a",
    ] {
        for op in ["stat", "open", "unlink", "truncate"] {
            assert!(
                b.request(req(json!({"op":op,"path":path}))).is_err(),
                "{op} {path}"
            );
        }
        for (from, to) in [("a", path), (path, "a")] {
            assert!(
                b.request(req(json!({"op":"rename","path":from,"to":to})))
                    .is_err()
            );
        }
    }
    assert_eq!(fs::read(dir.join("a")).unwrap(), b"file");
    assert_eq!(fs::read(f.0.join("private/secret")).unwrap(), b"secret");
}

#[test]
fn readonly_and_write_budget_apply_to_all_handles() {
    let f = Fixture::new();
    let dir = f.0.join("repo");
    fs::write(dir.join("a"), "a").unwrap();
    let mut b = Broker::new(f.open("repo").unwrap(), true);
    let open = req(json!({"op":"open","path":"a"}));
    let h = b.request(open).unwrap()["handle"].clone();
    for op in [
        "open", "write", "truncate", "create", "mkdir", "rename", "unlink", "rmdir",
    ] {
        let r = req(json!({"op":op,"writable":op=="open","path":"a","to":"b","handle":h}));
        assert_eq!(errno(&b.request(r).unwrap_err()), 30, "{op}");
    }
    let mut b = Broker::new(f.open("repo").unwrap(), false);
    let h = b
        .request(req(json!({"op":"open","path":"a","writable":true})))
        .unwrap()["handle"]
        .clone();
    let write = || req(json!({"op":"write","handle":h,"data":"Yg=="}));
    b.remaining = 0;
    assert_eq!(errno(&b.request(write()).unwrap_err()), 28);
    b.remaining = 10;
    fs::hard_link(dir.join("a"), dir.join("hidden")).unwrap();
    assert!(b.request(write()).is_err());
    assert_eq!(fs::read(dir.join("a")).unwrap(), b"a");
    assert!(
        b.request(req(json!({"op":"create","path":"suid","mode":0o4777})))
            .is_err()
    );
}

async fn rpc(client: &mut UnixStream, input: Value) -> Value {
    let bytes = serde_json::to_vec(&input).unwrap();
    client.write_u32(bytes.len() as u32).await.unwrap();
    client.write_all(&bytes).await.unwrap();
    let mut buf = vec![0; client.read_u32().await.unwrap() as usize];
    client.read_exact(&mut buf).await.unwrap();
    let result: Value = serde_json::from_slice(&buf).unwrap();
    assert_eq!(result.get("errno"), None, "{input} -> {result}");
    result
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn stream_roundtrip_and_a_broken_frame_never_replays_a_write() {
    let f = Fixture::new();
    let dir = f.0.join("repo");
    fs::write(dir.join("đích"), "old").unwrap();
    let (mut c, s) = UnixStream::pair().unwrap();
    let task = tokio::spawn(f.open("repo").unwrap().serve(s, false));
    let first = rpc(&mut c, json!({"op":"stat","path":"đích"})).await;
    let h = rpc(
        &mut c,
        json!({"op":"create","path":"tmp","writable":true,"mode":0o644}),
    )
    .await["handle"]
        .clone();
    rpc(&mut c, json!({"op":"write","handle":h,"data":"aGVsbG8="})).await;
    rpc(&mut c, json!({"op":"truncate","handle":h,"size":4})).await;
    rpc(&mut c, json!({"op":"sync","handle":h})).await;
    rpc(&mut c, json!({"op":"rename","path":"tmp","to":"đích"})).await;
    assert_eq!(fs::read(dir.join("đích")).unwrap(), b"hell");
    let now = rpc(&mut c, json!({"op":"stat","path":"đích"})).await;
    assert_ne!(first["ino"], now["ino"]);
    fs::write(dir.join("đích"), "test").unwrap();
    let read = rpc(&mut c, json!({"op":"read","handle":h,"size":64})).await;
    assert_eq!(read["data"], "dGVzdA==");
    rpc(&mut c, json!({"op":"close","handle":h})).await;
    rpc(&mut c, json!({"op":"mkdir","path":"dir","mode":0o755})).await;
    rpc(&mut c, json!({"op":"rmdir","path":"dir"})).await;
    c.write_u32(u32::MAX).await.unwrap();
    assert!(task.await.unwrap().is_err());
    assert_eq!(fs::read(dir.join("đích")).unwrap(), b"test");
}

#[cfg(target_os = "linux")]
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
#[ignore = "requires Go, /dev/fuse and fusermount3"]
async fn mounted_project() {
    let f = Fixture::new();
    fs::write(f.0.join("repo/mẫu.txt"), "original").unwrap();
    fs::write(f.0.join("repo/.env"), "hidden").unwrap();
    let sock = f.0.join("broker.sock");
    let listener = tokio::net::UnixListener::bind(&sock).unwrap();
    let mut guest = tokio::process::Command::new("go")
        .args(["test", "-count=1", "-run", "^TestProjectMount$", "."])
        .current_dir(std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("guest"))
        .env("HUB_GUEST_TEST_SOCKET", &sock)
        .kill_on_drop(true)
        .spawn()
        .unwrap();
    let (stream, _) = tokio::select! {
        result=listener.accept()=>result.unwrap(),
        status=guest.wait()=>panic!("guest failed to connect: {status:?}"),
    };
    let task = tokio::spawn(f.open("repo").unwrap().serve(stream, false));
    assert!(
        timeout(Duration::from_secs(30), guest.wait())
            .await
            .unwrap()
            .unwrap()
            .success()
    );
    assert!(task.await.unwrap().is_err());
}
