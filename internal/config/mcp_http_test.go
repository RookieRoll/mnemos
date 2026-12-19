package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func TestMCPHTTPDefaultsExposeSeventeenActiveAgents(t *testing.T) {
	d := config.Default().MCPHTTP
	if d.Enabled {
		t.Fatal("mcp_http.enabled should default false")
	}
	if d.ListenAddr != "127.0.0.1:18765" {
		t.Fatalf("listen_addr=%q", d.ListenAddr)
	}
	if d.SessionTimeout != "30m" {
		t.Fatalf("session_timeout=%q", d.SessionTimeout)
	}
	if len(d.AllowedAgents) != 17 {
		t.Fatalf("allowed_agents=%d, want 17", len(d.AllowedAgents))
	}
	want := []string{
		"pm-other", "dev-codex", "dev-opencode", "dev-pi", "bot-designer",
		"mausbot", "archive", "qa", "code-review", "plan-review", "architect",
		"kpi", "report", "pm-framework", "pm-docs", "pm-platform", "pm-pdlc",
	}
	if strings.Join(d.AllowedAgents, ",") != strings.Join(want, ",") {
		t.Fatalf("allowed_agents=%v, want %v", d.AllowedAgents, want)
	}
	seen := map[string]bool{}
	for _, id := range d.AllowedAgents {
		if len(id) == 0 || len(id) > 64 || id == "default" {
			t.Errorf("invalid default agent %q", id)
		}
		for i := 0; i < len(id); i++ {
			c := id[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && (c == '-' || c == '_')) {
				continue
			}
			t.Errorf("invalid default agent character %q in %q", c, id)
		}
		if seen[id] {
			t.Errorf("duplicate default agent %q", id)
		}
		seen[id] = true
	}
	// Default() must return a fresh slice so callers cannot mutate another Config.
	other := config.Default()
	other.MCPHTTP.AllowedAgents[0] = "mutated"
	if config.Default().MCPHTTP.AllowedAgents[0] == "mutated" {
		t.Error("Default shared AllowedAgents backing array")
	}
}

func TestMCPHTTPConfigLoadAndAutoCreate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf.toml")
	raw := `
[mcp_http]
enabled = true
listen_addr = "127.0.0.1:18765"
session_timeout = "2s"
allowed_agents = [
  "dev-pi",
  "dev-codex",
]
`
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MCPHTTP.Enabled || cfg.MCPHTTP.ListenAddr != "127.0.0.1:18765" || cfg.MCPHTTP.SessionTimeout != "2s" || len(cfg.MCPHTTP.AllowedAgents) != 2 {
		t.Fatalf("loaded mcp_http=%+v", cfg.MCPHTTP)
	}

	autoPath := filepath.Join(dir, "auto.toml")
	if _, err := config.Load(autoPath); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(autoPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "[mcp_http]") || !strings.Contains(string(body), "dev-pi") {
		t.Fatalf("auto config lacks mcp_http section: %s", body)
	}
}

func TestMCPHTTPConfigAcceptsReadableAgentIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf.toml")
	ids := []string{"a", "0", "dev-pi", "dev_pi", "bot-designer", strings.Repeat("a", 64)}
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		quoted = append(quoted, `"`+id+`"`)
	}
	raw := "[mcp_http]\nenabled = true\nallowed_agents = [" + strings.Join(quoted, ", ") + "]\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("valid readable agent IDs rejected: %v", err)
	}
	if len(cfg.MCPHTTP.AllowedAgents) != len(ids) {
		t.Fatalf("loaded allowed_agents=%v", cfg.MCPHTTP.AllowedAgents)
	}
}

func TestMCPHTTPConfigRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"wildcard listen", "[mcp_http]\nlisten_addr = \"0.0.0.0:18765\"\n"},
		{"empty host listen", "[mcp_http]\nlisten_addr = \":18765\"\n"},
		{"localhost name", "[mcp_http]\nlisten_addr = \"localhost:18765\"\n"},
		{"bad port", "[mcp_http]\nlisten_addr = \"127.0.0.1:70000\"\n"},
		{"bad timeout", "[mcp_http]\nsession_timeout = \"0s\"\n"},
		{"unparseable timeout", "[mcp_http]\nsession_timeout = \"soon\"\n"},
		{"default identity", "[mcp_http]\nallowed_agents = [\"default\"]\n"},
		{"empty identity", "[mcp_http]\nallowed_agents = [\"\"]\n"},
		{"uppercase identity", "[mcp_http]\nallowed_agents = [\"Dev-Pi\"]\n"},
		{"space identity", "[mcp_http]\nallowed_agents = [\"dev pi\"]\n"},
		{"slash identity", "[mcp_http]\nallowed_agents = [\"dev/pi\"]\n"},
		{"dot identity", "[mcp_http]\nallowed_agents = [\"dev.pi\"]\n"},
		{"dotdot identity", "[mcp_http]\nallowed_agents = [\"..\"]\n"},
		{"leading hyphen identity", "[mcp_http]\nallowed_agents = [\"-dev\"]\n"},
		{"leading underscore identity", "[mcp_http]\nallowed_agents = [\"_dev\"]\n"},
		{"overlong identity", "[mcp_http]\nallowed_agents = [\"" + strings.Repeat("a", 65) + "\"]\n"},
		{"duplicate identity", "[mcp_http]\nallowed_agents = [\"dev-pi\", \"dev-pi\"]\n"},
		{"enabled empty allowlist", "[mcp_http]\nenabled = true\nallowed_agents = []\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "conf.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err == nil {
				t.Fatalf("Load accepted invalid %s", tc.name)
			}
		})
	}
}
