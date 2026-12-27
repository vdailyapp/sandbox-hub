package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
)

const (
	agentID = 1000
	cli     = "/usr/local/bin/opencode"
	config  = "/run/hub-opencode.json"
)

func settings(h hello, baseURL string) ([]byte, error) {
	provider := map[string]any{
		"npm": "@ai-sdk/openai-compatible", "name": "Hub",
		"options": map[string]string{"baseURL": baseURL, "apiKey": "guest-loopback"},
		"models":  map[string]any{h.Model: map[string]any{"name": h.Model, "tool_call": true}},
	}
	return json.Marshal(map[string]any{
		"provider": map[string]any{"hub": provider}, "enabled_providers": []string{"hub"},
		"model": "hub/" + h.Model, "small_model": "hub/" + h.Model,
		"permission": map[string]string{
			"edit": "ask", "write": "ask", "bash": "ask", "shell": "ask", "execute": "ask",
			"webfetch": "deny", "websearch": "deny", "external_directory": "ask",
		},
		"mcp": map[string]any{}, "plugin": []string{}, "autoupdate": false, "share": "disabled",
	})
}

func agent(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = workspace
	// No inherited env or project plugins. The XDG config directory is
	// ephemeral even though conversation data survives on /home.
	cmd.Env = []string{
		"HOME=/home/agent", "USER=agent", "LOGNAME=agent", "SHELL=/bin/bash",
		"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "TERM=xterm-256color",
		"XDG_RUNTIME_DIR=/run/agent", "XDG_CONFIG_HOME=/run/agent/config",
		"XDG_CACHE_HOME=/home/agent/.cache", "XDG_DATA_HOME=/home/agent/.local/share",
		"OPENCODE_CONFIG=" + config, "OPENCODE_DISABLE_PROJECT_CONFIG=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_DEFAULT_PLUGINS=1",
		"OPENCODE_DISABLE_CLAUDE_CODE=1", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1", "OPENCODE_DISABLE_FILEWATCHER=1",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "DO_NOT_TRACK=1",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: agentID, Gid: agentID}}
	return cmd
}

func acp(ctx context.Context, listener net.Listener, app program) (<-chan error, error) {
	cmd := agent(context.Background(), app.argv[0], app.argv[1:]...)
	cmd.Env = append(cmd.Env, app.env...)
	cmd.SysProcAttr.Setpgid = true
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// Leave stderr on /dev/null. Never mix CLI diagnostics and JSON-RPC.
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		stopped := make(chan struct{})
		go func() {
			select {
			case <-stopped:
				return
			case <-ctx.Done():
				stdin.Close()
				syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				select {
				case <-stopped:
				case <-time.After(1500 * time.Millisecond):
					syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}
		}()
		conn, err := acceptHost(listener)
		if err == nil {
			listener.Close()
			go func() {
				io.Copy(stdin, conn)
				stdin.Close()
			}()
			_, err = io.Copy(conn, stdout)
			conn.Close()
		}
		if err != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		exit := cmd.Wait()
		close(stopped)
		done <- errors.Join(err, exit)
	}()
	return done, nil
}

func tmux(ctx context.Context, args ...string) *exec.Cmd {
	cmd := agent(ctx, "/usr/bin/tmux", append([]string{"-L", "project", "-f", "/dev/null"}, args...)...)
	// Starting a client must not require chdir on a busy FUSE mount.
	cmd.Dir = "/run/agent"
	return cmd
}

// Keep the server in the foreground. Its process lifetime, including when
// the last shell exits, is authoritative even under heavy filesystem load.
func startTmux(ctx context.Context, client func(context.Context, ...string) *exec.Cmd, dir string, program ...string) (*exec.Cmd, error) {
	server := client(ctx, "-D")
	server.Cancel = func() error { return server.Process.Signal(syscall.SIGTERM) }
	server.WaitDelay = time.Second
	if err := server.Start(); err != nil {
		return nil, err
	}
	startup, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	abort := func(err error) (*exec.Cmd, error) {
		server.Process.Kill()
		server.Wait()
		return nil, err
	}
	// -N prevents a startup race from spawning a second, detached server.
	for client(startup, "-N", "show-options", "-s", "exit-empty").Run() != nil {
		select {
		case <-startup.Done():
			return abort(startup.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	args := []string{"-N", "new-session", "-d", "-s", "project", "-c", dir, "-x", "120", "-y", "36", "--"}
	args = append(args, program...)
	// -D disables exit-empty. Enable it only once the session exists.
	args = append(args, ";", "set-option", "-s", "exit-empty", "on")
	if err := client(startup, args...).Run(); err != nil {
		return abort(err)
	}
	return server, nil
}

func terminal(ctx context.Context, listener net.Listener, app program) (<-chan error, error) {
	client := func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := tmux(ctx, args...)
		cmd.Env = append(cmd.Env, app.env...)
		return cmd
	}
	server, err := startTmux(ctx, client, workspace, app.argv...)
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	go func() {
		clients := make(chan struct{}, 8)
		for {
			conn, err := acceptHost(listener)
			if err != nil {
				return
			}
			select {
			case clients <- struct{}{}:
				go func() { defer func() { <-clients }(); attach(ctx, conn) }()
			default:
				conn.Close()
			}
		}
	}()
	return done, nil
}

func attach(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var flag [1]byte
	if _, err := io.ReadFull(conn, flag[:]); err != nil || flag[0] > 1 {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	args := []string{"attach-session", "-t", "project"}
	readonly := flag[0] == 1
	if readonly {
		args = append(args, "-r") // read-only,ignore-size
	}
	attachPTY(ctx, conn, tmux(ctx, args...), readonly)
}

func attachPTY(ctx context.Context, conn net.Conn, cmd *exec.Cmd, readonly bool) {
	tty, slave, err := pty.Open()
	if err != nil {
		return
	}
	defer tty.Close()
	defer slave.Close()
	// The daemon opened /dev/ptmx as root. Give the unprivileged tmux
	// client its own controlling terminal, including permission to reopen it.
	if err := slave.Chown(agentID, agentID); err != nil {
		return
	}
	if err := pty.Setsize(tty, &pty.Winsize{Cols: 120, Rows: 36}); err != nil {
		return
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if err := cmd.Start(); err != nil {
		return
	}
	slave.Close()
	// Reap only the attach client. The detached tmux server owns the session.
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	detached := make(chan struct{}, 2)
	// The initial tcsetattr in tmux flushes unread keystrokes. Hold input
	// until its first screen update, including on a very fast reconnect.
	ready := make(chan struct{})
	go func() {
		defer func() { detached <- struct{}{} }()
		buf := make([]byte, 4096)
		n, err := tty.Read(buf)
		if err != nil {
			return
		}
		close(ready)
		if _, err := conn.Write(buf[:n]); err == nil {
			io.Copy(conn, tty)
		}
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		return
	case <-detached:
		return
	case <-time.After(5 * time.Second):
		return
	}
	go func() {
		defer func() { detached <- struct{}{} }()
		for {
			data, err := readFrame(conn, blockSize+1)
			if err != nil || len(data) == 0 || readonly {
				return
			}
			switch data[0] {
			case 0:
				if _, err = tty.Write(data[1:]); err != nil {
					return
				}
			case 1:
				if len(data) != 5 {
					return
				}
				cols, rows := binary.BigEndian.Uint16(data[1:3]), binary.BigEndian.Uint16(data[3:])
				if cols == 0 || rows == 0 || cols > 1000 || rows > 1000 {
					return
				}
				if pty.Setsize(tty, &pty.Winsize{Cols: cols, Rows: rows}) != nil {
					return
				}
			default:
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
	case <-detached:
	}
}
