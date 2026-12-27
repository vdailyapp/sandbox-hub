// hub-guestd runs inside the Linux image. PID 1 mounts the private disk,
// brings up the loopback interface and powers down after this process exits.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/mdlayher/vsock"
)

const (
	controlPort  = 5000
	filePort     = 5001
	modelPort    = 5002
	acpPort      = 5003
	terminalPort = 5004
)

type hello struct {
	Version                         int
	Transport, Agent, Access, Model string
}

func handshake(r *bufio.Reader) (hello, error) {
	var h hello
	line, err := r.ReadSlice('\n')
	if err != nil {
		return h, err
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&h) != nil || decoder.Decode(new(any)) != io.EOF || h.Version != 1 ||
		(h.Access != "rw" && h.Access != "ro") ||
		(h.Transport != "terminal" && h.Transport != "acp") ||
		!(validModel(h) ||
			h.Agent == "shell" && h.Transport == "terminal" && h.Model == "") {
		return h, errors.New("invalid handshake")
	}
	return h, nil
}

func acceptHost(listener net.Listener) (net.Conn, error) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return nil, err
		}
		if remote, ok := conn.RemoteAddr().(*vsock.Addr); ok && remote.ContextID == vsock.Host {
			return conn, nil
		}
		conn.Close()
	}
}

func run() error {
	// Open control last. The host connects the other channels as soon as
	// CONNECT on port 5000 succeeds.
	ports := make(map[uint32]*vsock.Listener)
	for _, port := range []uint32{filePort, modelPort, terminalPort, acpPort, controlPort} {
		listener, err := vsock.ListenContextID(^uint32(0), port, nil)
		if err != nil {
			return err
		}
		defer listener.Close()
		ports[port] = listener
	}
	deadline := time.Now().Add(30 * time.Second)
	for _, port := range []uint32{controlPort, filePort, modelPort, acpPort} {
		if err := ports[port].SetDeadline(deadline); err != nil {
			return err
		}
	}
	ctrl, err := acceptHost(ports[controlPort])
	if err != nil {
		return err
	}
	defer ctrl.Close()
	ports[controlPort].Close()
	_ = ctrl.SetReadDeadline(deadline)
	reader := bufio.NewReaderSize(ctrl, 4096)
	h, err := handshake(reader)
	if err != nil {
		return err
	}
	_ = ctrl.SetReadDeadline(time.Time{})
	fileStream, err := acceptHost(ports[filePort])
	if err != nil {
		return err
	}
	defer fileStream.Close()
	ports[filePort].Close()
	broker := &files{stream: fileStream, lost: make(chan struct{}), codex: h.Agent == "codex"}
	var modelLost <-chan struct{}
	var baseURL string
	if h.Agent != "shell" {
		modelStream, err := acceptHost(ports[modelPort])
		if err != nil {
			return err
		}
		defer modelStream.Close()
		proxy := &proxy{h.Agent, h.Model, modelStream, make(chan struct{}, 1), make(chan struct{})}
		modelLost = proxy.lost
		baseURL, err = proxy.start()
		if err != nil {
			return err
		}
	}
	ports[modelPort].Close()
	if err := broker.mount(h.Access == "ro"); err != nil {
		return err
	}
	app, err := prepare(h, baseURL)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var session <-chan error
	switch h.Transport {
	case "terminal":
		ports[acpPort].Close()
		session, err = terminal(ctx, ports[terminalPort], app)
	case "acp":
		ports[terminalPort].Close()
		session, err = acp(ctx, ports[acpPort], app)
	}
	if err != nil {
		return err
	}
	if _, err = io.WriteString(ctrl, "READY\n"); err != nil {
		return err
	}
	control := make(chan error, 1)
	go func() {
		line, err := reader.ReadSlice('\n')
		if err == nil && string(line) != "STOP\n" {
			err = errors.New("invalid command")
		}
		control <- err
	}()
	select {
	case err = <-control:
	case err = <-session:
		session = nil
	case <-broker.lost:
		err = errors.New("file channel closed")
	case <-modelLost:
		err = errors.New("model channel closed")
	}
	cancel()
	ports[acpPort].Close()
	ports[terminalPort].Close()
	if session != nil {
		select {
		case <-session:
		case <-time.After(3 * time.Second):
			return errors.New("session shutdown timeout")
		}
	}
	syscall.Sync()
	if err != nil {
		return err
	}
	_, err = io.WriteString(ctrl, "EXIT\n")
	return err
}

func main() {
	if os.Geteuid() != 0 || run() != nil {
		os.Exit(1)
	}
}
