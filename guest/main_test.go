package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandshake(t *testing.T) {
	for line, valid := range map[string]bool{
		`{"version":1,"transport":"terminal","access":"rw","agent":"shell","model":""}`:        true,
		`{"version":1,"transport":"acp","access":"ro","agent":"opencode","model":"m"}`:         true,
		`{"version":2,"transport":"terminal","access":"rw","agent":"shell","model":""}`:        false,
		`{"version":1,"transport":"acp","access":"rw","agent":"shell","model":""}`:             false,
		`{"version":1,"transport":"terminal","access":"rw","agent":"shell","dir":"elsewhere"}`: false,
		strings.Repeat(" ", 4096): false,
	} {
		_, err := handshake(bufio.NewReaderSize(strings.NewReader(line+"\n"), 4096))
		if (err == nil) != valid {
			t.Fatal("unexpected handshake", line, err)
		}
	}
}

func TestAgentEnvironment(t *testing.T) {
	t.Setenv("HUB_TOKEN", "sentinel")
	t.Setenv("SSH_AUTH_SOCK", "sentinel")
	cmd := agent(t.Context(), cli, "acp")
	if cmd.Dir != workspace || cmd.SysProcAttr.Credential.Uid != 1000 {
		t.Fatal("agent identity")
	}
	env := strings.Join(cmd.Env, "\n")
	if strings.Contains(env, "sentinel") || !strings.Contains(env, "OPENCODE_DISABLE_PROJECT_CONFIG=1") {
		t.Fatal("environment isolation")
	}
	cfg, err := settings(hello{Model: "fixture"}, "http://127.0.0.1:8080/v1")
	var val struct {
		Model      string
		Permission map[string]string
		MCP        map[string]any
		Plugin     []string
	}
	if err != nil || json.Unmarshal(cfg, &val) != nil || val.Model != "hub/fixture" || val.Permission["bash"] != "ask" || len(val.MCP)+len(val.Plugin) != 0 {
		t.Fatal("invalid CLI configuration")
	}
}

func TestProxy(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	p := proxy{"opencode", "fixture", guest, make(chan struct{}, 1), make(chan struct{})}
	const url = "/v1/chat/completions"
	for _, bad := range []struct{ method, url, data string }{
		{"GET", url, ""}, {"POST", url + "?target=x", ""}, {"POST", url, `{"model":"other"}`},
	} {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest(bad.method, bad.url, strings.NewReader(bad.data)))
		if w.Code < 400 {
			t.Fatal("request should be denied")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const body = `{"model":"fixture","stream":true,"messages":[]}`
	request := func(ctx context.Context) <-chan *httptest.ResponseRecorder {
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
			req.Header.Set("Authorization", "sentinel")
			p.ServeHTTP(w, req)
			out <- w
		}()
		return out
	}
	host.SetDeadline(time.Now().Add(4 * time.Second))
	read := func(want string) {
		data, err := readFrame(host, maxPrompt)
		if err != nil || string(data) != want {
			t.Fatalf("invalid model frame %q %v", data, err)
		}
	}
	first := request(ctx)
	read(body)
	cancel()
	read("")
	binary.Write(host, binary.BigEndian, uint16(499))
	writeFrame(host, nil)
	if (<-first).Code != 499 {
		t.Fatal("missing cancellation")
	}
	second := request(t.Context())
	read(body)
	binary.Write(host, binary.BigEndian, uint16(200))
	writeFrame(host, []byte("data: "))
	writeFrame(host, []byte("ok\n\n"))
	writeFrame(host, nil)
	w := <-second
	if w.Code != 200 || w.Body.String() != "data: ok\n\n" || !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatal("bad streaming response")
	}
	if _, err := readFrame(strings.NewReader("\xff\xff\xff\xff"), maxPrompt); err == nil || err == io.EOF {
		t.Fatal("oversized frame accepted")
	}
}
