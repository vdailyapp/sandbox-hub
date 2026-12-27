// hub-sandbox is a root launcher, installed separately from the Hub.
// Only the configured non-root uid may issue a fixed HUB1 request.
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type machine struct {
	id         string
	generation uint64
	uid        int
	cmd        *exec.Cmd
	ready      bool
	done       chan struct{}
}

type launcher struct {
	owner   int
	slots   [2]int
	mu      sync.Mutex
	active  map[string]*machine
	verify  chan struct{}
	enabled bool
}

func hex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func peer(c *net.UnixConn, uid int, pid int) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	ok := false
	return raw.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		ok = err == nil && int(cred.Uid) == uid && (pid == 0 || int(cred.Pid) == pid)
	}) == nil && ok
}

func line(c io.Reader, limit int) string {
	var b [1]byte
	var out strings.Builder
	for i := 0; i < limit; i++ {
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return ""
		}
		if b[0] == '\n' {
			return out.String()
		}
		if b[0] < 32 || b[0] > 126 {
			return ""
		}
		out.WriteByte(b[0])
	}
	return ""
}

func (s *launcher) serve(c *net.UnixConn) {
	defer c.Close()
	if !peer(c, s.owner, 0) {
		return
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	msg := line(c, 256)
	c.SetWriteDeadline(time.Now().Add(20 * time.Second))
	if code := s.request(c, strings.Split(msg, " ")); code != "" {
		fmt.Fprintln(c, "ERR "+code)
	}
}

func (s *launcher) request(c *net.UnixConn, p []string) string {
	if len(p) < 2 || p[0] != "HUB1" {
		return "protocol"
	}
	if !s.enabled {
		return "cgroup"
	}
	if (p[1] == "PROBE" || p[1] == "CATALOG") && len(p) == 2 {
		select {
		case s.verify <- struct{}{}:
			defer func() { <-s.verify }()
		default:
			return "busy"
		}
		id, code := image("", p[1] == "CATALOG")
		if code != "" {
			return code
		}
		fmt.Fprintln(c, "OK "+id)
		return ""
	}
	if len(p) < 4 || !hex(p[2], 64) || !hex(p[3], 32) {
		return "protocol"
	}
	id := hash([]byte(fmt.Sprintf("%d:%s:%s", s.owner, p[2], p[3])))[:32]
	if len(p) == 4 && (p[1] == "RECOVER" || p[1] == "DESTROY") {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active[id] != nil || clean(id) != nil {
			return "busy"
		}
		if p[1] == "DESTROY" {
			if err := os.Remove(disks + id); err != nil && !os.IsNotExist(err) {
				return "disk"
			}
		}
		fmt.Fprintln(c, "OK")
		return ""
	}
	if len(p) != 6 {
		return "protocol"
	}
	generation, err := strconv.ParseUint(p[4], 10, 64)
	if err != nil || generation == 0 {
		return "protocol"
	}
	switch p[1] {
	case "START":
		if !hex(p[5], 64) {
			return "protocol"
		}
		return s.start(c, id, generation, p[5])
	case "CONNECT":
		port, err := strconv.ParseUint(p[5], 10, 32)
		if err != nil || port < 5000 || port > 5004 {
			return "protocol"
		}
		s.mu.Lock()
		m := s.active[id]
		ready := m != nil && m.ready && m.generation == generation
		s.mu.Unlock()
		if !ready {
			return "busy"
		}
		return m.bridge(c, port)
	}
	return "protocol"
}

func (s *launcher) reserve(id string, generation uint64) *machine {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[id] != nil || len(s.active) >= len(s.slots) {
		return nil
	}
	slot := s.slots[0]
	for _, m := range s.active {
		if m.uid == slot {
			slot = s.slots[1]
		}
	}
	m := &machine{id: id, generation: generation, uid: slot, done: make(chan struct{})}
	s.active[id] = m
	return m
}

func (s *launcher) start(c *net.UnixConn, id string, generation uint64, digest string) string {
	select {
	case s.verify <- struct{}{}:
	default:
		return "busy"
	}
	m := s.reserve(id, generation)
	if m == nil {
		<-s.verify
		return "busy"
	}
	code := "busy"
	if clean(id) == nil {
		code = m.boot(digest)
	}
	<-s.verify
	if code == "" {
		s.mu.Lock()
		m.ready = true
		s.mu.Unlock()
		supervise(c, m.cmd)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	close(m.done)
	delete(s.active, id)
	if clean(id) != nil {
		return "busy"
	}
	if code == "" {
		fmt.Fprintln(c, "OK")
	}
	return code
}

func supervise(c *net.UnixConn, cmd *exec.Cmd) {
	c.SetDeadline(time.Time{})
	stop := make(chan struct{})
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	go func() {
		defer close(stop)
		if _, err := fmt.Fprintln(c, "OK"); err != nil {
			return
		}
		// Any byte (explicit stop), EOF or read error revokes the lease.
		var b [1]byte
		c.Read(b[:])
	}()
	select {
	case <-stop:
		_ = cmd.Process.Kill()
		<-exited
	case <-exited:
		c.SetReadDeadline(time.Now())
		<-stop
	}
}

func (m *machine) bridge(c *net.UnixConn, port uint64) string {
	socket, err := net.DialTimeout("unix", jails+m.id+"/root/vsock", time.Second)
	if err != nil {
		return "connect"
	}
	defer socket.Close()
	conn := socket.(*net.UnixConn)
	if !peer(conn, m.uid, m.cmd.Process.Pid) {
		return "connect"
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		return "connect"
	}
	ack := line(conn, 32)
	if !strings.HasPrefix(ack, "OK ") {
		return "connect"
	}
	if _, err := strconv.ParseUint(ack[3:], 10, 32); err != nil {
		return "connect"
	}
	conn.SetDeadline(time.Time{})
	c.SetDeadline(time.Time{})
	if _, err := fmt.Fprintln(c, "OK"); err != nil {
		return ""
	}
	complete := make(chan struct{}, 2)
	relay := func(dst, src *net.UnixConn) { io.Copy(dst, src); dst.CloseWrite(); complete <- struct{}{} }
	go relay(c, conn)
	go relay(conn, c)
	for i := 0; i < 2; i++ {
		select {
		case <-complete:
		case <-m.done:
			return ""
		}
	}
	return ""
}

func main() {
	if os.Geteuid() != 0 || runtime.GOARCH != "amd64" || len(os.Args) != 4 {
		log.Fatal("usage: hub-sandbox HUB_UID VM_UID_1 VM_UID_2")
	}
	args := make([]int, 3)
	for i, value := range os.Args[1:] {
		uid, err := strconv.ParseUint(value, 10, 31)
		if err != nil || uid == 0 || uid == 65534 {
			log.Fatal("invalid UID")
		}
		args[i] = int(uid)
	}
	s := launcher{owner: args[0], slots: [2]int{args[1], args[2]}, active: make(map[string]*machine), verify: make(chan struct{}, 2)}
	if args[0] == args[1] || args[0] == args[2] || args[1] == args[2] {
		log.Fatal("UIDs must differ")
	}
	root, err := os.Open(store)
	if err != nil || syscall.Flock(int(root.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		log.Fatal("cannot lock store")
	}
	defer root.Close()
	info, err := root.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		log.Fatal("invalid store")
	}
	if err := controllers(); err != nil {
		log.Printf("cgroup setup: %v", err)
	} else if err := vacuum(); err != nil {
		log.Fatal(err)
	} else {
		s.enabled = true
	}
	path := runtimeDir + "/launcher.sock"
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	if os.Chmod(path, 0600) != nil || os.Chown(path, s.owner, 0) != nil {
		log.Fatal("socket permissions")
	}
	clients := make(chan struct{}, 32)
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			log.Fatal(err)
		}
		select {
		case clients <- struct{}{}:
			go func() { defer func() { <-clients }(); s.serve(c) }()
		default:
			c.Close()
		}
	}
}
