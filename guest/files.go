package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

const (
	workspace = "/workspace"
	blockSize = 128 << 10
)

type fileRequest struct {
	Op        string `json:"op"`
	Path      string `json:"path,omitempty"`
	To        string `json:"to,omitempty"`
	Handle    uint64 `json:"handle,omitempty"`
	Writable  bool   `json:"writable,omitempty"`
	Exclusive bool   `json:"exclusive,omitempty"`
	Mode      uint32 `json:"mode,omitempty"`
	Offset    int64  `json:"offset,omitempty"`
	Size      uint64 `json:"size,omitempty"`
	Data      []byte `json:"data,omitempty"`
}

type attr struct {
	Ino, Size, Mtime uint64
	Mode, Nsec       uint32
}

func (a attr) fuse(owner fuse.Owner) fuse.Attr {
	return fuse.Attr{
		Ino: a.Ino, Size: a.Size, Blocks: (a.Size + 511) / 512, Mode: a.Mode, Nlink: 1,
		Mtime: a.Mtime, Ctime: a.Mtime, Atime: a.Mtime, Mtimensec: a.Nsec,
		Ctimensec: a.Nsec, Atimensec: a.Nsec, Blksize: 4096,
		Owner: owner,
	}
}

type fileResponse struct {
	attr
	Attr    attr
	Handle  uint64
	N       uint32
	Data    []byte
	Entries []fuse.DirEntry
	Errno   syscall.Errno
}

type files struct {
	codex  bool
	stream net.Conn
	reader *bufio.Reader
	mu     sync.Mutex
	lost   chan struct{}
}

func (f *files) call(r fileRequest) (fileResponse, syscall.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out fileResponse
	select {
	case <-f.lost:
		return out, syscall.EIO
	default:
	}
	data, err := json.Marshal(r)
	if err != nil {
		return out, syscall.EINVAL
	}
	// On timeout the host may have already written the bytes. Do not retry
	// or risk consuming the next response as the acknowledgement.
	_ = f.stream.SetDeadline(time.Now().Add(15 * time.Second))
	// Send the length and payload together. Most FUSE requests and responses
	// fit in one vsock packet.
	if f.reader == nil {
		f.reader = bufio.NewReader(f.stream)
	}
	packet := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(packet, uint32(len(data)))
	copy(packet[4:], data)
	if n, err := f.stream.Write(packet); err == nil && n == len(packet) {
		buf, err := readFrame(f.reader, 2<<20)
		if err == nil && json.Unmarshal(buf, &out) == nil {
			return out, out.Errno
		}
	}
	close(f.lost)
	f.stream.Close()
	return fileResponse{}, syscall.EIO
}

var caches = []string{"node_modules", "target"}

// Codex tries to create empty mount targets for its own read-only masks.
// The host broker intentionally refuses hidden paths. Supply only the empty
// directories at the workspace root, without forwarding a lookup or mkdir.
func (f *files) mask(name string) (attr, bool) {
	if f.codex {
		for i, dir := range []string{".agents", ".aws", ".codex", ".git"} {
			if name == dir {
				return attr{Ino: ^uint64(0) - uint64(len(caches)+i+1), Mode: syscall.S_IFDIR | 0555}, true
			}
		}
	}
	return attr{}, false
}

func cache(name string) (attr, bool) {
	for i, dir := range caches {
		if dir == name {
			return attr{Ino: ^uint64(0) - uint64(i) - 1, Mode: syscall.S_IFDIR | 0755}, true
		}
	}
	return attr{}, false
}

type node struct {
	fs.Inode
	broker *files
	owner  fuse.Owner
}

func (n *node) child(ctx context.Context, a attr, out *fuse.EntryOut) *fs.Inode {
	out.Attr = a.fuse(n.owner)
	// Reuse only parent directory lookups during a walk. The broker still
	// revalidates the root and each component on every operation. Keep file
	// lookups, negative entries and contents uncached across opens.
	if a.Mode&syscall.S_IFMT == syscall.S_IFDIR {
		out.SetEntryTimeout(100 * time.Millisecond)
		out.SetAttrTimeout(100 * time.Millisecond)
	}
	return n.NewInode(ctx, &node{broker: n.broker, owner: n.owner}, fs.StableAttr{Mode: a.Mode & syscall.S_IFMT, Ino: a.Ino})
}

func (n *node) lookup(name string, fh fs.FileHandle) (attr, syscall.Errno) {
	if a, ok := n.broker.mask(name); ok {
		return a, 0
	}
	if a, ok := cache(name); ok {
		return a, 0
	}
	h, _ := fh.(*handle)
	r := fileRequest{Op: "stat", Path: name}
	if h != nil {
		r.Handle = h.id
	}
	out, e := n.broker.call(r)
	return out.attr, e
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	a, e := n.lookup(path.Join(n.Path(n.Root()), name), nil)
	if e != 0 {
		return nil, e
	}
	return n.child(ctx, a, out), 0
}

func (n *node) Getattr(_ context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	a, e := n.lookup(n.Path(n.Root()), fh)
	if e == 0 {
		out.Attr = a.fuse(n.owner)
	}
	return e
}

func (n *node) Setattr(_ context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	size, ok := in.GetSize()
	if !ok || in.Valid&(fuse.FATTR_MODE|fuse.FATTR_UID|fuse.FATTR_GID) != 0 {
		return syscall.EPERM
	}
	r := fileRequest{Op: "truncate", Path: n.Path(n.Root()), Size: size}
	if h, ok := fh.(*handle); ok {
		r.Handle = h.id
	}
	res, e := n.broker.call(r)
	if e == 0 {
		out.Attr = res.attr.fuse(n.owner)
	}
	return e
}

func (n *node) Readdir(context.Context) (fs.DirStream, syscall.Errno) {
	name := n.Path(n.Root())
	if _, ok := n.broker.mask(name); ok {
		return fs.NewListDirStream(nil), 0
	}
	res, e := n.broker.call(fileRequest{Op: "list", Path: name})
	if e != 0 {
		return nil, e
	}
	if name == "" {
		for _, dir := range caches {
			a, _ := cache(dir)
			res.Entries = append(res.Entries, fuse.DirEntry{Name: dir, Mode: syscall.S_IFDIR, Ino: a.Ino})
		}
	}
	return fs.NewListDirStream(res.Entries), 0
}

func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	res, e := n.broker.call(fileRequest{Op: "mkdir", Path: path.Join(n.Path(n.Root()), name), Mode: mode &^ syscall.S_IFMT})
	if e != 0 {
		return nil, e
	}
	return n.child(ctx, res.Attr, out), 0
}

func (n *node) Rename(_ context.Context, name string, parent fs.InodeEmbedder, to string, flags uint32) syscall.Errno {
	if flags > 1 {
		return syscall.EINVAL
	}
	_, e := n.broker.call(fileRequest{Op: "rename", Path: path.Join(n.Path(n.Root()), name),
		To: path.Join(parent.EmbeddedInode().Path(n.Root()), to), Exclusive: flags == 1})
	return e
}

func (n *node) Rmdir(_ context.Context, name string) syscall.Errno {
	_, e := n.broker.call(fileRequest{Op: "rmdir", Path: path.Join(n.Path(n.Root()), name)})
	return e
}

func (n *node) Unlink(_ context.Context, name string) syscall.Errno {
	_, e := n.broker.call(fileRequest{Op: "unlink", Path: path.Join(n.Path(n.Root()), name)})
	return e
}

func (n *node) Create(ctx context.Context, name string, flags, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	res, e := n.broker.call(fileRequest{Op: "create", Path: path.Join(n.Path(n.Root()), name), Mode: mode &^ syscall.S_IFMT, Writable: flags&syscall.O_ACCMODE != 0})
	if e != 0 {
		return nil, nil, 0, e
	}
	return n.child(ctx, res.Attr, out), &handle{n.broker, res.Handle}, fuse.FOPEN_DIRECT_IO, 0
}

func (n *node) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	res, e := n.broker.call(fileRequest{Op: "open", Path: n.Path(n.Root()), Writable: flags&syscall.O_ACCMODE != 0})
	if e != 0 {
		return nil, 0, e
	}
	h := &handle{n.broker, res.Handle}
	if flags&syscall.O_TRUNC != 0 {
		if _, e = n.broker.call(fileRequest{Op: "truncate", Handle: h.id}); e != 0 {
			h.Release(context.Background())
			return nil, 0, e
		}
	}
	return h, fuse.FOPEN_DIRECT_IO, 0
}

type handle struct {
	broker *files
	id     uint64
}

func (h *handle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	res, e := h.broker.call(fileRequest{Op: "read", Handle: h.id, Offset: off, Size: uint64(len(dest))})
	if e != 0 {
		return nil, e
	}
	if len(res.Data) > len(dest) {
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(res.Data), 0
}

func (h *handle) Write(_ context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	res, e := h.broker.call(fileRequest{Op: "write", Handle: h.id, Offset: off, Data: data})
	return res.N, e
}

func (h *handle) Fsync(context.Context, uint32) syscall.Errno {
	_, e := h.broker.call(fileRequest{Op: "sync", Handle: h.id})
	return e
}

func (h *handle) Release(context.Context) syscall.Errno {
	_, e := h.broker.call(fileRequest{Op: "close", Handle: h.id})
	return e
}

func mountOptions(readonly bool) *fs.Options {
	zero := time.Duration(0)
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
	if readonly {
		flags |= syscall.MS_RDONLY
	}
	return &fs.Options{
		MountOptions: fuse.MountOptions{
			DirectMountStrict: true, DirectMountFlags: flags, AllowOther: true, Options: []string{"default_permissions"},
			FsName: "project", Name: "hub", MaxBackground: 8, MaxWrite: blockSize, DisableReadDirPlus: true, DisableXAttrs: true,
		},
		NullPermissions: true, EntryTimeout: &zero, AttrTimeout: &zero, NegativeTimeout: &zero,
	}
}

func (f *files) mount(readonly bool) error {
	root := &node{broker: f, owner: fuse.Owner{Uid: agentID, Gid: agentID}}
	if _, err := fs.Mount(workspace, root, mountOptions(readonly)); err != nil {
		return err
	}
	// These mountpoints are synthetic, so host caches are never read or modified.
	for _, dir := range caches {
		if err := syscall.Mount("/home/"+dir, workspace+"/"+dir, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("cache mount %s: %w", dir, err)
		}
	}
	return nil
}
