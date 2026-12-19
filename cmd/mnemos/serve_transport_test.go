package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func TestResolveServeTransportExplicitHTTPConflictRules(t *testing.T) {
	mcpEnabled := config.Default()
	mcpEnabled.MCPHTTP.Enabled = true
	mcpEnabled.MCPHTTP.ListenAddr = "127.0.0.1:18765"
	mcpDisabled := config.Default()
	restConfig := config.Default()
	restConfig.Server.Transport = "http"
	restConfig.Server.HTTPAddr = "127.0.0.1:18080"

	cases := []struct {
		name            string
		cfg             config.Config
		httpFlag        string
		mcpFlag         string
		httpExplicit    bool
		mcpExplicit     bool
		wantMCP         string
		wantREST        bool
		wantHTTPAddr    string
		wantErrContains string
	}{
		{
			name: "explicit http conflicts with mcp_http enabled",
			cfg:  mcpEnabled, httpFlag: "127.0.0.1:18080", httpExplicit: true,
			wantErrContains: "--http cannot be combined",
		},
		{
			name: "explicit http conflicts with explicit mcp-http",
			cfg:  mcpDisabled, httpFlag: "127.0.0.1:18080", mcpFlag: "127.0.0.1:18765",
			httpExplicit: true, mcpExplicit: true,
			wantErrContains: "--http cannot be combined",
		},
		{
			name: "explicit mcp-http rejects empty address",
			cfg:  mcpDisabled, mcpExplicit: true,
			wantErrContains: "--mcp-http requires a listen address",
		},
		{
			name: "explicit http works when mcp_http disabled",
			cfg:  mcpDisabled, httpFlag: "127.0.0.1:18080", httpExplicit: true,
			wantREST: true, wantHTTPAddr: "127.0.0.1:18080",
		},
		{
			name:    "config mcp_http enabled selects mcp mode",
			cfg:     mcpEnabled,
			wantMCP: "127.0.0.1:18765",
		},
		{
			name: "explicit mcp-http overrides config address",
			cfg:  mcpEnabled, mcpFlag: "127.0.0.1:18766", mcpExplicit: true,
			wantMCP: "127.0.0.1:18766",
		},
		{
			name:     "config server transport http still selects rest",
			cfg:      restConfig,
			wantREST: true, wantHTTPAddr: "127.0.0.1:18080",
		},
		{
			name: "default selects stdio",
			cfg:  mcpDisabled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveServeTransport(tc.cfg, tc.httpFlag, tc.mcpFlag, tc.httpExplicit, tc.mcpExplicit)
			if tc.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("err=%v want substring %q", err, tc.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.MCPHTTPAddr != tc.wantMCP || got.RESTHTTP != tc.wantREST || got.HTTPAddr != tc.wantHTTPAddr {
				t.Fatalf("transport=%+v want mcp=%q rest=%v http=%q", got, tc.wantMCP, tc.wantREST, tc.wantHTTPAddr)
			}
		})
	}
}

func TestServeConfigAcceptsReadableAllowedAgentsForMCPHTTP(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	body := "[storage]\npath = \"" + filepath.ToSlash(filepath.Join(dir, "mnemos.db")) + "\"\n[mcp_http]\nenabled = true\nlisten_addr = \"127.0.0.1:18765\"\nsession_timeout = \"30m\"\nallowed_agents = [\"dev-pi\", \"bot-designer\", \"pm-other\"]\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load rejected readable allowed_agents: %v", err)
	}
	if strings.Join(cfg.MCPHTTP.AllowedAgents, ",") != "dev-pi,bot-designer,pm-other" {
		t.Fatalf("allowed_agents=%v", cfg.MCPHTTP.AllowedAgents)
	}
	transport, err := resolveServeTransport(cfg, "", "", false, false)
	if err != nil || transport.MCPHTTPAddr != "127.0.0.1:18765" || transport.RESTHTTP {
		t.Fatalf("transport=%+v err=%v", transport, err)
	}

	badPath := filepath.Join(dir, "bad.toml")
	bad := "[mcp_http]\nenabled = true\nallowed_agents = [\"Dev-Pi\"]\n"
	if err := os.WriteFile(badPath, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(badPath); err == nil || !strings.Contains(err.Error(), "invalid Bot ID") {
		t.Fatalf("uppercase allowed_agent error=%v", err)
	}
}

func TestParseServeLogLevel(t *testing.T) {
	for raw, want := range map[string]slog.Level{"": slog.LevelInfo, "info": slog.LevelInfo, "DEBUG": slog.LevelDebug, "warn": slog.LevelWarn, "error": slog.LevelError} {
		got, err := parseServeLogLevel(raw)
		if err != nil || got != want {
			t.Fatalf("parseServeLogLevel(%q)=%v,%v want %v", raw, got, err, want)
		}
	}
	if _, err := parseServeLogLevel("trace"); err == nil || !strings.Contains(err.Error(), "invalid --log-level") {
		t.Fatalf("invalid level error=%v", err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCaptureStandardStreamsRoutesStdoutAndStderr(t *testing.T) {
	var buf syncBuffer
	restore, err := captureStandardStreams(&buf)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "stdout-captured-line")
	fmt.Fprintln(os.Stderr, "stderr-captured-line")
	restore()
	out := buf.String()
	if !strings.Contains(out, "stdout-captured-line") || !strings.Contains(out, "stderr-captured-line") {
		t.Fatalf("captured stdio=%q", out)
	}
}

func TestRunServeRejectsExplicitHTTPWithMCPHTTPEnabled(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "should-not-open.db")
	cfgPath := filepath.Join(dir, "config.toml")
	body := "[storage]\npath = \"" + filepath.ToSlash(dbPath) + "\"\n[mcp]\nprofile = \"core\"\n[mcp_http]\nenabled = true\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runServe(context.Background(), []string{"--config", cfgPath, "--http", "127.0.0.1:18080"})
	if err == nil || !strings.Contains(err.Error(), "--http cannot be combined") {
		t.Fatalf("runServe error=%v", err)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatalf("storage opened despite rejected transport: stat=%v", statErr)
	}
}
