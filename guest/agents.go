package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

type program struct {
	argv, env []string
}

var modelName = regexp.MustCompile(`^[a-zA-Z0-9_.:/@+-]{1,200}$`)
var geminiName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,199}$`)

func validModel(h hello) bool {
	switch h.Agent {
	case "claude", "codex", "opencode":
		return modelName.MatchString(h.Model)
	case "agy":
		return geminiName.MatchString(h.Model)
	}
	return false
}

func command(h hello, origin string) (program, error) {
	var p program
	acp := h.Transport == "acp"
	switch h.Agent {
	case "shell":
		if acp {
			return p, errors.New("shell has no ACP transport")
		}
		p.argv = []string{"/bin/bash", "--noprofile", "--norc", "-i"}
	case "opencode":
		p.argv = []string{cli, "--log-level", "error"}
		if acp {
			p.argv = []string{cli, "acp"}
		}
	case "claude":
		p.argv = []string{"/usr/local/bin/claude", "--model", h.Model, "--strict-mcp-config", "--setting-sources", ""}
		p.env = []string{
			"ANTHROPIC_BASE_URL=" + origin, "ANTHROPIC_API_KEY=guest-loopback",
			"ANTHROPIC_MODEL=" + h.Model, "ANTHROPIC_DEFAULT_HAIKU_MODEL=" + h.Model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL=" + h.Model, "ANTHROPIC_DEFAULT_OPUS_MODEL=" + h.Model,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1",
		}
		if acp {
			p.argv = []string{"/usr/local/bin/claude-agent-acp"}
			p.env = append(p.env, "CLAUDE_CODE_EXECUTABLE=/usr/local/bin/claude", "CLAUDE_AGENT_ACP_PROTOCOL=v1")
		}
	case "codex":
		// The signed image contains a standalone CLI, without a package
		// manager or the shared background daemon's installation tree.
		p.argv = []string{"/usr/local/bin/codex", "--no-daemon"}
		p.env = []string{"OPENAI_API_KEY=guest-loopback", "CODEX_HOME=/home/agent/.codex"}
		if acp {
			p.argv = []string{"/usr/bin/node", "/usr/local/bin/codex-acp.mjs"}
			p.env = append(p.env, "CODEX_PATH=/usr/local/bin/codex", "CODEX_API_KEY=guest-loopback")
		}
	case "agy":
		p.env = []string{"GEMINI_API_KEY=guest-loopback", "GOOGLE_GEMINI_BASE_URL=" + origin}
		p.argv = []string{"/usr/local/bin/agy", "--no-server", "--model", h.Model}
		if acp {
			p.argv = []string{"/usr/local/bin/agy", "acp", "--disable-telemetry", "--include-default-customizations=false"}
		}
	default:
		return p, errors.New("unsupported agent")
	}
	return p, nil
}

// The home disk persists across boots and can contain symlinks. Only uid
// 1000 may touch CLI state. Refresh the loopback URL before every launch.
func writeSettings(dir, file string, data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := agent(ctx, "/bin/sh", "-ec", `umask 077
mkdir -p "$1"
if [ "$2" = .claude.json ] && [ -e "$1/$2" ]; then exit 0; fi
cat > "$1/$2"`, "sh", dir, file)
	cmd.Dir = "/run/agent"
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Run()
}

func prepare(h hello, baseURL string) (program, error) {
	if err := os.Mkdir("/run/agent", 0700); err != nil {
		return program{}, err
	}
	if err := os.Chown("/run/agent", agentID, agentID); err != nil {
		return program{}, err
	}
	app, err := command(h, strings.TrimSuffix(baseURL, "/v1"))
	if err != nil {
		return program{}, err
	}
	switch h.Agent {
	case "claude":
		// The first-use wizard probes api.anthropic.com directly, before
		// loading the gateway. Leave project trust and permissions untouched.
		return app, writeSettings("/home/agent", ".claude.json", []byte(`{"hasCompletedOnboarding":true,"theme":"dark","customApiKeyResponses":{"approved":["guest-loopback"],"rejected":[]}}`))
	case "opencode":
		body, err := settings(h, baseURL)
		if err != nil {
			return program{}, err
		}
		return app, os.WriteFile(config, body, 0444)
	case "codex":
		body := fmt.Sprintf(`model = %q
model_provider = "hub"
check_for_update_on_startup = false
web_search = "disabled"
[model_providers.hub]
name = "Hub"
base_url = %q
env_key = "OPENAI_API_KEY"
wire_api = "responses"
supports_websockets = false
`, h.Model, baseURL)
		return app, writeSettings("/home/agent/.codex", "config.toml", []byte(body))
	case "agy":
		return app, writeSettings("/home/agent/.gemini/antigravity-cli", "settings.json", []byte(`{"modelProvider":"gemini"}`))
	}
	return app, nil
}
