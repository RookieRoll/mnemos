package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func TestDeliveryConfigurationDefaultsAndLegacyFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty file", ""},
		{"old file", "[search]\ndefault_limit = 7\n[mcp]\nprofile = \"maintenance\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "old.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := config.LoadReadOnly(path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Retrieval.Mode != "push" || got.Experiment.Enabled || got.NativeMemory.Enabled || got.Experiment.CollectPrompts || got.Experiment.CollectCommands || got.Experiment.CollectPaths {
				t.Fatalf("legacy file enabled optional delivery: %+v", got)
			}
			if tc.name == "old file" && (got.Search.DefaultLimit != 7 || got.MCP.Profile != "maintenance") {
				t.Fatalf("legacy settings changed: %+v", got)
			}
		})
	}
}

func TestDeliveryConfigurationValidatesOptions(t *testing.T) {
	for _, tc := range []struct{ name, body, errorPart string }{
		{"unknown retrieval mode", "[retrieval]\nmode = \"unknown\"\n", "retrieval.mode"},
		{"empty retrieval mode", "[retrieval]\nmode = \"\"\n", "retrieval.mode"},
		{"native root missing", "[native_memory]\nenabled = true\n", "native_memory.root"},
		{"experiment version missing", "[experiment]\nenabled = true\n", "experiment.version"},
		{"experiment start missing", "[experiment]\nenabled = true\nversion = \"v1\"\n", "experiment.start"},
		{"raw export missing", "[experiment]\ncollect_prompts = true\n", "experiment.export_path"},
		{"raw collection needs experiment", "[experiment]\ncollect_prompts = true\nexport_path = \"exports\"\n", "experiment.enabled"},
		{"invalid retention", "[experiment]\nretention = \"0s\"\n", "experiment.retention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := config.LoadReadOnly(path)
			if err == nil || !strings.Contains(err.Error(), tc.errorPart) {
				t.Fatalf("error = %v, want %s", err, tc.errorPart)
			}
		})
	}
}

func TestRetrievalIndexModeLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.toml")
	if err := os.WriteFile(path, []byte("[retrieval]\nmode = \"index\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadReadOnly(path)
	if err != nil || got.Retrieval.Mode != "index" {
		t.Fatalf("index mode: %+v %v", got.Retrieval, err)
	}
}

func TestDeliveryConfigurationResolvesSelectedPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := "[native_memory]\nenabled = true\nroot = \"claude\"\n[experiment]\nexport_path = \"exports\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.NativeMemory.Root != filepath.Join(dir, "claude") || got.Experiment.ExportPath != filepath.Join(dir, "exports") {
		t.Fatalf("paths = %+v", got)
	}
}
