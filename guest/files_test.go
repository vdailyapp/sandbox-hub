package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestCodexMountTargets(t *testing.T) {
	f := &files{codex: true}
	for _, dir := range []string{".agents", ".aws", ".codex", ".git"} {
		if a, ok := f.mask(dir); !ok || a.Mode != syscall.S_IFDIR|0555 {
			t.Fatal("missing read-only mask", dir)
		}
		if _, ok := (&files{}).mask(dir); ok {
			t.Fatal("unexpected mask", dir)
		}
	}
	for _, other := range []string{"nested/.git", ".git/config", ".ssh", ".env"} {
		if _, ok := f.mask(other); ok {
			t.Fatal("unexpected mountpoint", other)
		}
	}
}

func TestFileStreamFailure(t *testing.T) {
	host, guest := net.Pipe()
	defer guest.Close()
	go func() {
		defer host.Close()
		data, err := readFrame(host, 1<<20)
		var r fileRequest
		if err != nil || json.Unmarshal(data, &r) != nil || r.Op != "write" || r.Handle != 3 || string(r.Data) != "one" {
			t.Error("unexpected write")
		}
		host.Write([]byte{0, 0, 0, 16, '{'})
	}()
	client := &files{stream: guest, lost: make(chan struct{})}
	h := handle{client, 3}
	_, e := h.Write(context.Background(), []byte("one"), 0)
	if e != syscall.EIO {
		t.Fatalf("write: %v", e)
	}
	if e = h.Fsync(context.Background(), 0); e != syscall.EIO {
		t.Fatalf("sync: %v", e)
	}
}

func TestFileAttributes(t *testing.T) {
	var reply fileResponse
	if err := json.Unmarshal([]byte(`{"ino":42,"mode":33188,"size":5,"mtime":1024,"nsec":15}`), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.attr.Ino != 42 || reply.attr.Mode != syscall.S_IFREG|0644 || reply.attr.Size != 5 || reply.attr.Mtime != 1024 || reply.attr.Nsec != 15 {
		t.Fatal(reply)
	}
	var created fileResponse
	if err := json.Unmarshal([]byte(`{"attr":{"ino":17},"handle":100}`), &created); err != nil || created.Attr.Ino != 17 || created.Handle != 100 {
		t.Fatal(created)
	}
}

// The opt-in Rust integration test supplies the broker socket and fixture.
// User-mode fusermount3 exercises the same callbacks as the guest kernel.
func TestProjectMount(t *testing.T) {
	sock := os.Getenv("HUB_GUEST_TEST_SOCKET")
	if sock == "" {
		t.Skip("started by the Rust mounted_project test")
	}
	guest, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	client := &files{stream: guest, lost: make(chan struct{})}
	opts := mountOptions(false)
	opts.DirectMountStrict = false
	opts.AllowOther = false
	mounted := t.TempDir()
	host := filepath.Join(filepath.Dir(sock), "repo")
	// Keep default_permissions enabled for runners whose account differs from the guest.
	owner := fuse.Owner{Uid: uint32(os.Geteuid()), Gid: uint32(os.Getegid())}
	server, err := fs.Mount(mounted, &node{broker: client, owner: owner}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := server.Unmount(); err != nil {
			t.Error(err)
		}
	}()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(file string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(file)
		check(err)
		if !bytes.Equal(got, want) {
			t.Fatalf("read %s: %d bytes, want %d", file, len(got), len(want))
		}
	}
	check(os.Mkdir(filepath.Join(mounted, "new"), 0755))
	tmp := filepath.Join(mounted, "new", "save.tmp")
	// Reuse a parent lookup while the host atomically replaces its child.
	hostTmp := filepath.Join(host, "new", "save.tmp")
	check(os.WriteFile(hostTmp, []byte("v1"), 0644))
	read(tmp, []byte("v1"))
	check(os.WriteFile(hostTmp+".next", []byte("version two"), 0644))
	check(os.Rename(hostTmp+".next", hostTmp))
	read(tmp, []byte("version two"))
	check(os.Remove(hostTmp))
	if _, err := os.Open(tmp); !os.IsNotExist(err) {
		t.Fatalf("stale file after host unlink: %v", err)
	}
	target := filepath.Join(mounted, "mẫu.txt")
	if _, err = os.Stat(filepath.Join(mounted, ".env")); !os.IsNotExist(err) {
		t.Fatalf("hidden file: %v", err)
	}
	read(target, []byte("original"))
	data := bytes.Repeat([]byte("hello"), 100000)
	f, err := os.Create(tmp)
	check(err)
	_, err = f.Write(data)
	check(err)
	check(f.Sync())
	check(f.Close())
	info, err := os.Stat(tmp)
	check(err)
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != owner.Uid || stat.Gid != owner.Gid {
		t.Fatalf("nested file owner: %d:%d, want %d:%d", stat.Uid, stat.Gid, owner.Uid, owner.Gid)
	}
	check(os.Rename(tmp, target))
	read(filepath.Join(host, "mẫu.txt"), data)
	read(target, data)
	check(os.Truncate(target, 4))
	read(filepath.Join(host, "mẫu.txt"), []byte("hell"))
	check(os.WriteFile(filepath.Join(host, "mẫu.txt"), []byte("host update"), 0644))
	read(target, []byte("host update"))
	entries, err := os.ReadDir(mounted)
	check(err)
	if len(entries) != 4 {
		t.Fatalf("unexpected listing: %v", entries)
	}
	check(os.Remove(target))
	check(os.Remove(filepath.Join(mounted, "new")))
}
