package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunServeRejectsManagedFixedAgentIDBeforeOpeningStorage(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "should-not-open.db")
	cfgPath := filepath.Join(dir, "config.toml")
	body := "[storage]\npath = \"" + filepath.ToSlash(dbPath) + "\"\n[access]\nmanaged = true\n[mcp]\nprofile = \"core\"\nfixed_agent_id = \"agent-fixed\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runServe(context.Background(), []string{"--config", cfgPath})
	if err == nil || !strings.Contains(err.Error(), "fixed_agent_id") {
		t.Fatalf("runServe error=%v", err)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatalf("storage opened despite rejected config: stat=%v", statErr)
	}
}
