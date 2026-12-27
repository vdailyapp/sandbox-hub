package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Use a separate tmux server and a throwaway home. The unprivileged runner
// must own the slave PTY for the same chown as in the Linux guest.
func TestTerminalReconnect(t *testing.T) {
	if os.Getuid() != agentID || os.Getgid() != agentID {
		t.Skip("runs as guest uid/gid 1000")
	}
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux")
	}
	dir := t.TempDir()
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	client := func(ctx context.Context, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, binary, append([]string{"-S", filepath.Join(dir, "fixture.sock"), "-f", "/dev/null"}, args...)...)
		c.Dir = dir
		c.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "TERM=xterm-256color", "LANG=C.UTF-8", "SHELL=/bin/bash"}
		c.SysProcAttr = &syscall.SysProcAttr{}
		return c
	}
	cmd := func(args ...string) *exec.Cmd { return client(ctx, args...) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	server, err := startTmux(ctx, client, dir, "/bin/bash", "--noprofile", "--norc", "-i")
	must(err)
	defer cmd("kill-server").Run()
	must(cmd("set-option", "-g", "status", "off").Run())
	attach := func(line, want string) {
		t.Helper()
		host, guest := net.Pipe()
		defer host.Close()
		host.SetDeadline(time.Now().Add(3 * time.Second))
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer guest.Close()
			attachPTY(ctx, guest, cmd("attach-session", "-t", "project"), false)
		}()
		var output strings.Builder
		buf := make([]byte, 8192)
		must(writeFrame(host, []byte{1, 0, 109, 0, 35}))
		must(writeFrame(host, append([]byte{0}, []byte(line+"\r")...)))
		for !strings.Contains(output.String(), want) {
			n, err := host.Read(buf)
			if err != nil {
				t.Fatalf("expected %q: %v, got %q", want, err, output.String())
			}
			output.Write(buf[:n])
		}
		host.Close()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	attach("export MARKER=retained; echo ${MARKER}1", "retained1")
	// SIGWINCH has to traverse both the tmux client and its server before
	// the shell sees it. Poll the pane size without blocking further input.
	attach("for i in {1..20}; do stty size; [ \"$COLUMNS\" = 109 ] && break; sleep .05; done", "35 109")
	attach("echo ${MARKER}3", "retained3")
	// A delayed server must survive longer than the old probe timeout.
	pid, err := cmd("display-message", "-p", "#{pid}").Output()
	must(err)
	if strings.TrimSpace(string(pid)) != strconv.Itoa(server.Process.Pid) {
		t.Fatal("tmux forked an unsupervised server")
	}
	must(server.Process.Signal(syscall.SIGSTOP))
	time.Sleep(1600 * time.Millisecond)
	must(server.Process.Signal(syscall.SIGCONT))
	attach("echo ${MARKER}4", "retained4")
	must(cmd("send-keys", "-t", "project", "exit", "Enter").Run())
	must(server.Wait())
}
