package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestImageAgents(t *testing.T) {
	m := manifest{Inputs: map[string]string{"claude": hash(nil), "codex-acp.mjs": hash(nil), "agy": "bad"}}
	if m.agents() != "opencode" {
		t.Fatal("partial bundles must not be offered")
	}
	for _, name := range []string{"claude-agent-acp", "codex", "bwrap", "agy"} {
		m.Inputs[name] = hash([]byte(name))
	}
	if m.agents() != "opencode,claude,codex,agy" {
		t.Fatal(m.agents())
	}
}

func TestSignedImage(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	m := manifest{ABI: 1, Guest: 1, Backend: "firecracker", Arch: "x86_64", Version: "test", Firecracker: "1.18.0", Inputs: map[string]string{}}
	for _, name := range []string{"opencode", "kernel.config", "hub-init", "hub-guestd", "base"} {
		m.Inputs[name] = hash([]byte(name))
	}
	data, _ := json.Marshal(m)
	sig := ed25519.Sign(priv, data)
	if _, err := verify(data, sig, der, hash(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := verify(data, sig, der, hash(nil)); err == nil {
		t.Fatal("ignored pinned digest")
	}
	if _, err := verify(append(data, ' '), sig, der, hash(append(data, ' '))); err == nil {
		t.Fatal("accepted modified manifest")
	}
	for _, change := range []func(*manifest){
		func(m *manifest) { m.ABI++ }, func(m *manifest) { m.Guest++ }, func(m *manifest) { m.Arch = "arm64" },
		func(m *manifest) { m.Backend = "vz" }, func(m *manifest) { m.Inputs = nil },
	} {
		other := m
		change(&other)
		body, _ := json.Marshal(other)
		if _, err := verify(body, ed25519.Sign(priv, body), der, hash(body)); err == nil {
			t.Fatal("ignored image compatibility")
		}
	}
}

func TestFixedEnvelope(t *testing.T) {
	s := launcher{enabled: true, slots: [2]int{101, 102}, active: make(map[string]*machine)}
	key := strings.Repeat("e", 64) + " " + strings.Repeat("0", 32)
	for _, msg := range []string{
		"HUB1 CREATE /etc/passwd", "HUB1 DESTROY ../x y", "HUB1 PROBE extra", "HUB2 PROBE",
		"HUB1 START " + key + " 1 /root/kernel", "HUB1 START " + key + " 0 " + hash(nil),
		"HUB1 START " + key + " 1 " + hash(nil) + " --no-seccomp",
		"HUB1 CONNECT " + key + " 1 4999", "HUB1 CONNECT " + key + " 1 5005",
	} {
		if s.request(nil, strings.Split(msg, " ")) != "protocol" {
			t.Fatalf("accepted %q", msg)
		}
	}
	if line(strings.NewReader(strings.Repeat("x", 257)+"\n"), 256) != "" {
		t.Fatal("oversized")
	}
	a := s.reserve("a", 1)
	b := s.reserve("b", 2)
	if a == nil || b == nil || a.uid == b.uid || s.reserve("c", 3) != nil || s.reserve("a", 4) != nil {
		t.Fatal("slots")
	}
	if s.request(nil, strings.Split("HUB1 CONNECT "+key+" 2 5000", " ")) != "busy" {
		t.Fatal("stale generation")
	}
}

func pair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "socket")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c.(*net.UnixConn)
	}
	return conn(fds[0]), conn(fds[1])
}

func TestLeaseWaitsForExit(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		hub, monitor := pair(t)
		if !peer(hub, os.Geteuid(), os.Getpid()) || peer(hub, os.Geteuid()+1, 0) || peer(hub, os.Geteuid(), os.Getpid()+1) {
			t.Fatal("bad credential check")
		}
		cmd := exec.Command("/bin/sleep", "15")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Process.Kill()
		done := make(chan struct{})
		go func() { supervise(monitor, cmd); close(done) }()
		hub.SetDeadline(time.Now().Add(time.Second))
		if line(hub, 32) != "OK" {
			t.Fatal("missing ACK")
		}
		if explicit {
			hub.Write([]byte("!"))
		} else {
			hub.Close()
		}
		select {
		case <-done:
			if cmd.ProcessState == nil {
				t.Fatal("child not reaped")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lost lease did not stop child")
		}
	}
}

func TestJailConfiguration(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cmd := jailer("/controlled", "fixed", 105, dir)
	args := strings.Join(cmd.Args, " ")
	flags := uintptr(syscall.CLONE_NEWPID | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC)
	if cmd.Env == nil || len(cmd.Env) != 0 || !cmd.SysProcAttr.UseCgroupFD || cmd.SysProcAttr.Cloneflags&flags != flags ||
		strings.Contains(args, "--no-seccomp") || !strings.Contains(args, "--no-api") || !strings.Contains(args, "--uid 105 --gid 105") {
		t.Fatal("unsafe jail")
	}
	var cfg map[string]any
	if json.Unmarshal([]byte(config), &cfg) != nil || cfg["network-interfaces"] != nil || cfg["mmds-config"] != nil {
		t.Fatal("unexpected device")
	}
	if dir := os.Getenv("HUB_TEST_IMAGE"); dir != "" {
		for _, binary := range []string{"firecracker", "jailer"} {
			if !compatible(dir+"/"+binary, "1.18.0") || compatible(dir+"/"+binary, "0.0.1") {
				t.Fatal("expected static 1.18.0 " + binary)
			}
		}
	}
}

func TestBridgeAcknowledgment(t *testing.T) {
	r := strings.NewReader("OK 1073741824\nREADY\n")
	host := strings.TrimPrefix(line(r, 32), "OK ")
	if _, err := strconv.ParseUint(host, 10, 32); err != nil || line(r, 32) != "READY" {
		t.Fatal("consumed guest frame")
	}
}
