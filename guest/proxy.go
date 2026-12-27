package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/netutil"
)

const maxPrompt = 8 << 20

func readFrame(r io.Reader, limit uint32) ([]byte, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if n > limit {
		return nil, errors.New("oversized frame")
	}
	buf := make([]byte, n)
	_, err := io.ReadFull(r, buf)
	return buf, err
}

func writeFrame(w io.Writer, buf []byte) error {
	if err := binary.Write(w, binary.BigEndian, uint32(len(buf))); err != nil {
		return err
	}
	if len(buf) == 0 {
		return nil
	}
	n, err := w.Write(buf)
	if n != len(buf) && err == nil {
		return io.ErrShortWrite
	}
	return err
}

// The loopback endpoint accepts only the selected CLI's routes. Only a JSON
// body traverses vsock. The hostname, HTTP headers and auth end here.
type proxy struct {
	agent    string
	model    string
	upstream net.Conn
	busy     chan struct{}
	lost     chan struct{}
}

func (p *proxy) operation(uri string) string {
	switch p.agent {
	case "opencode":
		if uri == "/v1/chat/completions" {
			return "generate"
		}
	case "codex":
		if uri == "/v1/responses" {
			return "generate"
		}
	case "claude":
		switch strings.TrimSuffix(uri, "?beta=true") {
		case "/v1/messages":
			return "generate"
		case "/v1/messages/count_tokens":
			return "count"
		}
	case "agy":
		// ACP chooses a display model. Hub always pins the upstream model.
		name, op, ok := strings.Cut(strings.TrimPrefix(uri, "/v1beta/models/"), ":")
		if !ok || !strings.HasPrefix(uri, "/v1beta/models/") || !geminiName.MatchString(name) {
			return ""
		}
		switch op {
		case "streamGenerateContent?alt=sse":
			return "stream"
		case "generateContent":
			return "generate"
		case "countTokens":
			return "count"
		}
	}
	return ""
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op := p.operation(r.RequestURI)
	if r.Method != "POST" || op == "" {
		http.NotFound(w, r)
		return
	}
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	case <-r.Context().Done():
		return
	}
	select {
	case <-p.lost:
		http.Error(w, "model unavailable", 502)
		return
	default:
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPrompt))
	if err != nil {
		http.Error(w, "invalid body", 413)
		return
	}
	var input struct {
		Model  string
		Stream bool
	}
	if json.Unmarshal(body, &input) != nil || (p.agent != "agy" && input.Model != p.model) {
		http.Error(w, "invalid model", 400)
		return
	}
	if p.agent == "agy" || p.agent == "claude" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || fields == nil {
			http.Error(w, "invalid request", 400)
			return
		}
		fields["model"], _ = json.Marshal(p.model)
		fields["_hubOp"], _ = json.Marshal(op)
		body, err = json.Marshal(fields)
		if err != nil || len(body) > maxPrompt {
			http.Error(w, "invalid body", 413)
			return
		}
		if p.agent == "agy" {
			input.Stream = op == "stream"
		}
	}
	if err := p.relay(w, r.Context(), body, input.Stream); err != nil {
		close(p.lost)
		p.upstream.Close()
		// Do not turn a truncated completion into a successful end of stream.
		panic(http.ErrAbortHandler)
	}
}

func (p *proxy) relay(w http.ResponseWriter, ctx context.Context, body []byte, stream bool) error {
	conn := p.upstream
	_ = conn.SetDeadline(time.Now().Add(200 * time.Second))
	if err := writeFrame(conn, body); err != nil {
		return err
	}
	// Cancellation signals the current request and drains its terminator.
	// Join before releasing the stream so it cannot cancel a later request.
	sent := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(sent)
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if writeFrame(conn, nil) != nil {
			conn.Close()
		}
	})
	defer func() {
		if !stop() {
			<-sent
		}
	}()
	var status uint16
	if err := binary.Read(conn, binary.BigEndian, &status); err != nil {
		return err
	}
	if status < 200 || status >= 600 {
		return errors.New("invalid model status")
	}
	if stream && status < 300 {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(int(status))
	var total int
	for {
		chunk, err := readFrame(conn, 65536)
		if err != nil || len(chunk) == 0 {
			return err
		}
		total += len(chunk)
		if total > 32<<20 {
			return errors.New("model response too large")
		}
		if ctx.Err() == nil {
			if _, err := w.Write(chunk); err == nil {
				http.NewResponseController(w).Flush()
			}
		}
	}
}

func (p *proxy) start() (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := http.Server{
		Handler: p, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 210 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	go srv.Serve(netutil.LimitListener(listener, 8))
	return "http://" + listener.Addr().String() + "/v1", nil
}
