package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	store      = "/var/lib/hub-sandbox"
	runtimeDir = "/run/hub-sandbox"
	gib        = 1 << 30
)

// Only root can install assets. A manifest covers the VMM pair as well as
// both disks and the boot kernel. Never use a file name from a manifest.
type manifest struct {
	ABI         int
	Guest       int
	Arch        string
	Backend     string
	Version     string
	Firecracker string
	Files       map[string]string
	Inputs      map[string]string
}

func hash(value []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(value))
}

func verify(data, signature, der []byte, id string) (*manifest, error) {
	public, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := public.(ed25519.PublicKey)
	var m manifest
	if !ok || !ed25519.Verify(key, data, signature) || hash(data) != id ||
		json.Unmarshal(data, &m) != nil || m.ABI != 1 || m.Guest != 1 ||
		m.Arch != "x86_64" || m.Backend != "firecracker" || m.Version == "" || m.Firecracker == "" {
		return nil, fmt.Errorf("invalid manifest")
	}
	for _, name := range []string{"opencode", "hub-guestd", "base", "kernel.config", "hub-init"} {
		if !hex(m.Inputs[name], 64) {
			return nil, fmt.Errorf("missing digest")
		}
	}
	return &m, nil
}

func regular(path string, expected string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&022 != 0 {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	digest := sha256.New()
	_, err = io.Copy(digest, file)
	return err == nil && fmt.Sprintf("%x", digest.Sum(nil)) == expected
}

func compatible(path, version string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if f.Machine != elf.EM_X86_64 {
		return false
	}
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			return false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = []string{}
	out, err := cmd.Output()
	first, _, _ := strings.Cut(string(out), "\n")
	return err == nil && strings.EqualFold(strings.TrimSpace(first), filepath.Base(path)+" v"+version)
}

func kvm() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	v, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0xae00, 0) // KVM_GET_API_VERSION
	return v == 12 && errno == 0
}

// Caller holds one of the bounded verification slots.
func image(id string, catalog bool) (string, string) {
	if !kvm() {
		return "", "kvm"
	}
	if id == "" {
		data, err := os.ReadFile(store + "/active")
		if err != nil {
			return "", "missing"
		}
		id = strings.TrimSpace(string(data))
	}
	if !hex(id, 64) {
		return "", "image"
	}
	dir := store + "/images/" + id
	data, e1 := os.ReadFile(dir + "/manifest.json")
	sig, e2 := os.ReadFile(dir + "/manifest.sig")
	key, e3 := os.ReadFile(store + "/trusted.der")
	if e1 != nil || e2 != nil || e3 != nil {
		return "", "missing"
	}
	m, err := verify(data, sig, key, id)
	if err != nil {
		return "", "image"
	}
	for _, file := range []string{"kernel", "rootfs.ext4", "home.ext4"} {
		if _, err := os.Lstat(dir + "/" + file); os.IsNotExist(err) {
			return "", "missing"
		}
		if !regular(dir+"/"+file, m.Files[file]) {
			return "", "image"
		}
	}
	for _, file := range []string{"firecracker", "jailer"} {
		path := dir + "/" + file
		if !regular(path, m.Files[file]) || !compatible(path, m.Firecracker) {
			return "", "binary"
		}
	}
	if catalog {
		id += " " + m.agents()
	}
	return id, ""
}

func (m *manifest) agents() string {
	agents := []string{"opencode"}
	for _, bundle := range [][]string{{"claude", "claude-agent-acp"}, {"codex", "codex-acp.mjs", "bwrap"}, {"agy"}} {
		complete := true
		for _, name := range bundle {
			complete = complete && hex(m.Inputs[name], 64)
		}
		if complete {
			agents = append(agents, bundle[0])
		}
	}
	return strings.Join(agents, ",")
}

// The guest expands this signed seed on first boot. It is never mounted or
// parsed on the host. Reserve disk space before exposing a new home to a VM.
func home(path, seed string, generation uint64, uid int) error {
	if generation == 1 {
		var fs syscall.Statfs_t
		if syscall.Statfs(store, &fs) != nil || fs.Bavail*uint64(fs.Bsize) < 9*gib {
			return fmt.Errorf("space")
		}
		in, err := os.Open(seed)
		if err != nil {
			return err
		}
		defer in.Close()
		tmp, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if err = syscall.Fallocate(int(tmp.Fd()), 0, 0, 8*gib); err != nil {
			return err
		}
		if n, err := io.Copy(tmp, in); err != nil || n != 128<<20 {
			return fmt.Errorf("invalid seed")
		}
		if err = tmp.Sync(); err != nil {
			return err
		}
		if err = os.Link(tmp.Name(), path); err != nil {
			return err
		}
		if err = os.Remove(tmp.Name()); err != nil {
			return err
		}
	}
	f, err := os.Lstat(path)
	if err != nil || !f.Mode().IsRegular() || f.Size() != 8*gib || f.Sys().(*syscall.Stat_t).Nlink != 1 {
		return fmt.Errorf("missing or invalid disk")
	}
	return os.Chown(path, uid, uid)
}
