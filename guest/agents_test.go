package main

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGuestPrograms(t *testing.T) {
	for _, tc := range []struct{ name, terminal, acp, key string }{
		{"claude", "/usr/local/bin/claude", "/usr/local/bin/claude-agent-acp", "ANTHROPIC_API_KEY"},
		{"codex", "/usr/local/bin/codex", "/usr/bin/node", "OPENAI_API_KEY"},
		{"agy", "/usr/local/bin/agy", "/usr/local/bin/agy", "GEMINI_API_KEY"},
	} {
		for transport, exe := range map[string]string{"terminal": tc.terminal, "acp": tc.acp} {
			h := hello{Version: 1, Agent: tc.name, Transport: transport, Access: "ro", Model: "test-1"}
			helloJSON, _ := json.Marshal(h)
			if _, err := handshake(bufio.NewReader(strings.NewReader(string(helloJSON) + "\n"))); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tc.key, "sentinel")
			p, err := command(h, "http://127.0.0.1:9876")
			if err != nil || p.argv[0] != exe {
				t.Fatal(tc, transport, err)
			}
			if tc.name == "codex" && transport == "terminal" && !strings.Contains(strings.Join(p.argv, " "), "--no-daemon") {
				t.Fatal("standalone Codex needs --no-daemon")
			}
			env := strings.Join(p.env, "\n")
			if strings.Contains(env, "sentinel") || !strings.Contains(env, tc.key+"=guest-loopback") {
				t.Fatal("credentials")
			}
		}
	}
	for _, h := range []hello{{Agent: "unknown", Model: "x"}, {Agent: "codex", Model: "a\nb"}, {Agent: "agy", Model: "../x"}, {Agent: "claude"}} {
		if validModel(h) {
			t.Fatal(h)
		}
	}
}

func TestProviderRoutes(t *testing.T) {
	for _, tc := range []struct{ agent, uri, op, body string }{
		{"claude", "/v1/messages?beta=true", "generate", `{"model":"pinned","stream":true,"messages":[]}`},
		{"claude", "/v1/messages/count_tokens", "count", `{"model":"pinned","messages":[]}`},
		{"codex", "/v1/responses", "", `{"model":"pinned","input":[],"stream":true}`},
		{"agy", "/v1beta/models/display:streamGenerateContent?alt=sse", "stream", `{"contents":[],"_hubOp":"inject"}`},
		{"agy", "/v1beta/models/display:countTokens", "count", `{"contents":[]}`},
	} {
		host, guest := net.Pipe()
		p := proxy{tc.agent, "pinned", guest, make(chan struct{}, 1), make(chan struct{})}
		for _, uri := range []string{"/v1/chat/completions", "/v1/files", tc.uri + "?extra=yes", "/v1beta/models/../x:generateContent"} {
			if p.operation(uri) != "" {
				t.Fatal("unsafe endpoint", uri)
			}
		}
		_ = host.SetDeadline(time.Now().Add(2 * time.Second))
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.ServeHTTP(w, httptest.NewRequest("POST", tc.uri, strings.NewReader(tc.body)))
		}()
		data, err := readFrame(host, maxPrompt)
		var frame struct {
			Model string
			Op    string `json:"_hubOp"`
		}
		if err != nil || json.Unmarshal(data, &frame) != nil || frame.Model != "pinned" || frame.Op != tc.op {
			t.Fatal(string(data), err)
		}
		if _, err := host.Write([]byte{0, 200, 0, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
		<-done
		guest.Close()
		host.Close()
		if (tc.op != "count") != (w.Header().Get("Content-Type") == "text/event-stream") {
			t.Fatal("incorrect response type", tc)
		}
	}
}
