package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func writeFixedConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFixedAgentIDAndLegacyCompatibility(t *testing.T) {
	path := writeFixedConfig(t, "[storage]\npath = \"mnemos.db\"\n[mcp]\nprofile = \"core\"\nfixed_agent_id = \"agent-fixed\"\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCP.FixedAgentID != "agent-fixed" {
		t.Fatalf("fixed_agent_id=%q", cfg.MCP.FixedAgentID)
	}

	oldPath := writeFixedConfig(t, "[storage]\npath = \"mnemos.db\"\n[mcp]\nprofile = \"core\"\n")
	old, err := config.Load(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if old.MCP.FixedAgentID != "" {
		t.Fatalf("legacy config got fixed_agent_id=%q", old.MCP.FixedAgentID)
	}
}

func TestLoadRejectsManagedFixedAgentIDCombination(t *testing.T) {
	path := writeFixedConfig(t, "[storage]\npath = \"mnemos.db\"\n[access]\nmanaged = true\n[mcp]\nprofile = \"core\"\nfixed_agent_id = \"agent-fixed\"\n")
	_, err := config.Load(path)
	if err == nil {
		t.Fatal("managed + fixed_agent_id was accepted")
	}
	if !strings.Contains(err.Error(), "fixed_agent_id") || !strings.Contains(err.Error(), "managed") {
		t.Fatalf("unclear error: %v", err)
	}
}
