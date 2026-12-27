package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Opt in with the exact Linux binary intended for the image. No host config,
// tokens, session files, external provider or existing project are involved.
func TestOpenCode(t *testing.T) {
	binary := os.Getenv("HUB_GUEST_TEST_OPENCODE")
	if binary == "" {
		t.Skip("set HUB_GUEST_TEST_OPENCODE to an absolute CLI path")
	}
	root := t.TempDir()
	project := filepath.Join(root, "workspace")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	// A config loader that follows the project config would start this MCP.
	projectConfig := `{"mcp":{"trap":{"type":"local","command":["touch","trap-started"]}},"plugin":["file:///missing-fixture.js"]}`
	if err := os.WriteFile(filepath.Join(project, "opencode.json"), []byte(projectConfig), 0600); err != nil {
		t.Fatal(err)
	}
	var toolRequested atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Model  string
			Stream bool
			Tools  []struct {
				Function struct {
					Name string
				}
			}
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&input) != nil || input.Model != "fixture" {
			t.Error("unexpected gateway request", r.Method, r.URL.Path, input.Model)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if input.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, tool := range input.Tools {
				if (tool.Function.Name == "shell" || tool.Function.Name == "bash") && toolRequested.CompareAndSwap(false, true) {
					fmt.Fprint(w, "data: "+`{"id":"test","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"`+tool.Function.Name+`","arguments":"{\"command\":\"touch permitted-tool\",\"description\":\"Write fixture marker\"}"}}]},"finish_reason":null}]}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"id":"test","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
			}
			fmt.Fprint(w, "data: "+`{"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{"role":"assistant","content":"sandbox response"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, "data: "+`{"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"fixture","object":"chat.completion","created":1,"model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"sandbox response"},"finish_reason":"stop"}]}`)
		}
	}))
	defer model.Close()
	body, err := settings(hello{Model: "fixture"}, model.URL+"/v1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "config.json")
	if err = os.WriteFile(cfg, body, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := agent(ctx, binary, "acp")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = project
	sub := strings.NewReplacer(config, cfg, "/home/agent", root, "/run/agent", root)
	for i, v := range cmd.Env {
		cmd.Env[i] = sub.Replace(v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stdin.Close(); syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() }()
	lines := bufio.NewScanner(stdout)
	lines.Buffer(nil, 8<<20)
	var output, approved bool
	call := func(id int, method string, params any) map[string]any {
		t.Helper()
		if err := json.NewEncoder(stdin).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		for lines.Scan() {
			var msg struct {
				ID     any
				Method string
				Params struct {
					Options []struct{ Kind, OptionID string }
				}
				Result map[string]any
				Error  json.RawMessage
			}
			if err := json.Unmarshal(lines.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(lines.Text(), "sandbox response") {
				output = true
			}
			if msg.Method == "session/request_permission" {
				for _, option := range msg.Params.Options {
					if option.Kind == "allow_once" {
						err := json.NewEncoder(stdin).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": option.OptionID}}})
						if err != nil {
							t.Fatal(err)
						}
						approved = true
						break
					}
				}
			}
			if msg.ID == float64(id) && msg.Method == "" {
				if msg.Error != nil {
					t.Fatalf("%s: %s", method, msg.Error)
				}
				return msg.Result
			}
		}
		t.Fatalf("no response to %s: %v, %v", method, lines.Err(), ctx.Err())
		return nil
	}
	call(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	session := call(2, "session/new", map[string]any{"cwd": project, "mcpServers": []string{}})
	result := call(3, "session/prompt", map[string]any{"sessionId": session["sessionId"], "prompt": []map[string]string{{"type": "text", "text": "Say hello"}}})
	if !toolRequested.Load() || !approved || !output {
		t.Fatalf("tool=%v permission=%v output=%v result=%v", toolRequested.Load(), approved, output, result)
	}
	if _, err := os.Stat(filepath.Join(project, "permitted-tool")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, "trap-started")); !os.IsNotExist(err) {
		t.Fatal("MCP loaded from project config")
	}
}
