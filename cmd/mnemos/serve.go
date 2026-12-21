package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/api"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/logrotate"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/project"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
	"github.com/polyxmedia/mnemos/internal/version"
)

// buildRumination is defined in commands.go as newRumination; serve
// re-uses that helper so the rumination wiring stays in one place.

// runServe starts the MCP stdio server (default) or the HTTP server when
// --http is passed. Logs go to stderr so they don't pollute the stdio
// JSON-RPC stream on stdout.
func runServe(ctx context.Context, args []string) error {
	return runServeWithHost(ctx, args, nil)
}

type serveTransport struct {
	MCPHTTPAddr string
	RESTHTTP    bool
	HTTPAddr    string
}

func parseServeLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, usageErrorf("serve: invalid --log-level %q (want debug|info|warn|error)", raw)
	}
}

// resolveServeTransport makes explicit --http mutually exclusive with
// --mcp-http and [mcp_http] enabled = true instead of silently ignoring the
// explicit legacy HTTP flag.
func resolveServeTransport(cfg config.Config, httpFlag, mcpHTTPFlag string, httpExplicit, mcpHTTPExplicit bool) (serveTransport, error) {
	if httpExplicit && (mcpHTTPExplicit || cfg.MCPHTTP.Enabled) {
		return serveTransport{}, usageErrorf("serve: --http cannot be combined with --mcp-http or [mcp_http] enabled = true")
	}
	if mcpHTTPExplicit && mcpHTTPFlag == "" {
		return serveTransport{}, usageErrorf("serve: --mcp-http requires a listen address")
	}
	mcpAddr := mcpHTTPFlag
	if mcpAddr == "" && cfg.MCPHTTP.Enabled {
		mcpAddr = cfg.MCPHTTP.ListenAddr
	}
	if mcpAddr != "" {
		return serveTransport{MCPHTTPAddr: mcpAddr}, nil
	}
	if httpFlag != "" || cfg.Server.Transport == "http" {
		addr := httpFlag
		if addr == "" {
			addr = cfg.Server.HTTPAddr
		}
		return serveTransport{RESTHTTP: true, HTTPAddr: addr}, nil
	}
	return serveTransport{}, nil
}

// captureStandardStreams redirects Go-level os.Stdout/os.Stderr writes into dst
// so both standard streams share the server's bounded rotating log writer.
func captureStandardStreams(dst io.Writer) (func(), error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(dst, outR)
		_ = outR.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(dst, errR)
		_ = errR.Close()
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			os.Stdout, os.Stderr = oldOut, oldErr
			_ = outW.Close()
			_ = errW.Close()
			wg.Wait()
		})
	}, nil
}

func runServeWithHost(ctx context.Context, args []string, hostSession func(*http.Request) (access.Identity, bool, error)) error {
	fs := newCommandFlagSet("serve")
	httpAddr := fs.String("http", "", "start HTTP server on ADDR instead of stdio (e.g. :8080)")
	mcpHTTPAddrFlag := fs.String("mcp-http", "", "start the Streamable HTTP MCP server on loopback ADDR (default 127.0.0.1:18765 when enabled by config)")
	cfgPath := fs.String("config", "", "path to config file")
	logFile := fs.String("log-file", "", "write serve logs to a runtime-rotated file instead of stderr")
	logMaxBytes := fs.Int64("log-max-bytes", 20*1024*1024, "maximum active serve log size before runtime rotation")
	logMaxArchives := fs.Int("log-max-archives", 5, "maximum rotated serve log archives (.1..N)")
	logLevelFlag := fs.String("log-level", "info", "serve log level: debug|info|warn|error")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	logLevel, err := parseServeLogLevel(*logLevelFlag)
	if err != nil {
		return err
	}

	if fs.NArg() != 0 {
		return usageErrorf("unexpected positional arguments")
	}
	explicitConfig, explicitHTTP, explicitMCPHTTP := false, false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			explicitConfig = true
		case "http":
			explicitHTTP = true
		case "mcp-http":
			explicitMCPHTTP = true
		}
	})
	path, err := selectConfigPath(ctx, *cfgPath, explicitConfig)
	if err != nil {
		return err
	}
	if explicitConfig {
		ctx = config.ContextWithPath(ctx, path)
	}
	cfg, err := loadOperationConfig(ctx)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	transport, err := resolveServeTransport(cfg, *httpAddr, *mcpHTTPAddrFlag, explicitHTTP, explicitMCPHTTP)
	if err != nil {
		return err
	}
	mcpHTTPAddr := transport.MCPHTTPAddr
	mcpHTTPMode := mcpHTTPAddr != ""
	var mcpHTTPSessionTimeout time.Duration
	if mcpHTTPMode {
		if err := mcp.ValidateLoopbackAddr(mcpHTTPAddr); err != nil {
			return err
		}
		mcpHTTPSessionTimeout, err = time.ParseDuration(cfg.MCPHTTP.SessionTimeout)
		if err != nil || mcpHTTPSessionTimeout <= 0 {
			return fmt.Errorf("mcp-http: session_timeout must be a positive duration, got %q", cfg.MCPHTTP.SessionTimeout)
		}
		if cfg.Access.Managed {
			return fmt.Errorf("mcp-http: access.managed is not supported with fixed HTTP identities")
		}
	}

	var logWriter *logrotate.Writer
	var restoreStreams func()
	logOutput := io.Writer(os.Stderr)
	if *logFile != "" {
		if *logMaxBytes <= 0 {
			return usageErrorf("serve: --log-max-bytes must be positive")
		}
		if *logMaxArchives < 1 {
			return usageErrorf("serve: --log-max-archives must be at least 1")
		}
		logWriter, err = logrotate.New(*logFile, *logMaxBytes, *logMaxArchives)
		if err != nil {
			return fmt.Errorf("open serve log: %w", err)
		}
		logOutput = logWriter
		defer func() {
			if restoreStreams != nil {
				restoreStreams()
			}
			_ = logWriter.Close()
		}()
		if mcpHTTPMode {
			restoreStreams, err = captureStandardStreams(logWriter)
			if err != nil {
				return fmt.Errorf("capture serve stdio: %w", err)
			}
		}
	}

	logger := slog.New(slog.NewTextHandler(logOutput, &slog.HandlerOptions{Level: logLevel}))
	slog.SetDefault(logger)

	db, err := openStorageDB(ctx, cfg)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer db.Close()

	embedder := selectEmbedder(ctx, cfg.Embedding)
	logger.Info("embedding", "provider", embedder.Model(), "dim", embedder.Dimension())

	injLog := injection.NewLogger(db.Injections(), nil)
	scopeCaps := serveScopeCapabilities(cfg, transport, mcpHTTPMode, hostSession)
	mem := memory.NewService(memoryServiceConfigWithPolicies(cfg.Search, cfg.Verification, cfg.GlobalPublication, scopeCaps, db.Observations(), embedder, injLog))
	sess := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	rum := newRumination(cfg, db, skl)
	var nativeIndex *native.Service
	if cfg.NativeMemory.Enabled {
		nativeIndex = native.NewService(native.Config{Store: db.Native(), Roots: []string{cfg.NativeMemory.Root}})
	}
	pw := prewarm.NewService(prewarmServiceConfig(cfg, db, rum, injLog))
	maintenance, err := newMaintenanceRuntime(cfg, db, mem, skl, rum, db.Sessions(), db.Injections(), logger)
	if err != nil {
		return fmt.Errorf("build maintenance runtime: %w", err)
	}
	continuitySvc := continuityflow.New(serveContinuityFlowConfig(cfg,
		continuity.New(continuity.Config{Store: db.Continuity()}), sess, pw, maintenance, nil))

	if mcpHTTPMode {
		baseCfg := mcp.Config{
			Flow:       continuitySvc,
			Name:       "mnemos",
			Version:    version.Version,
			Profile:    cfg.MCP.Profile,
			Memory:     mem,
			Native:     nativeIndex,
			Sessions:   sess,
			Skills:     skl,
			Touches:    db.Touches(),
			Prewarm:    pw,
			Cues:       memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
			Rumination: rum,
			Logger:     logger,
		}
		httpMCP, err := mcp.NewHTTPServer(mcp.HTTPConfig{
			Base:           baseCfg,
			AllowedAgents:  cfg.MCPHTTP.AllowedAgents,
			ListenAddr:     mcpHTTPAddr,
			SessionTimeout: mcpHTTPSessionTimeout,
			Logger:         logger,
			HealthCheck: func(checkCtx context.Context) error {
				return db.SQL().PingContext(checkCtx)
			},
			OpenBacklog: sess.OpenBacklog,
		})
		if err != nil {
			return fmt.Errorf("build mcp http server: %w", err)
		}
		if backlog, backlogErr := sess.OpenBacklog(ctx); backlogErr == nil && backlog.Count > 0 {
			logger.Warn("unclosed sessions detected at startup",
				"open_sessions", backlog.Count,
				"oldest_started_at", backlog.OldestStartedAt.UTC().Format(time.RFC3339),
				"cleanup", "mnemos sessions close --stale 24h")
		}
		logger.Info("mnemos serve (mcp-http)",
			"version", version.Version,
			"addr", mcpHTTPAddr,
			"identities", httpMCP.Identities(),
			"routing_mode", httpMCP.RoutingMode(),
			"session_timeout", mcpHTTPSessionTimeout.String(),
			"db", storageLocation(cfg))
		if err := httpMCP.Serve(ctx); err != nil {
			return fmt.Errorf("serve mcp-http: %w", err)
		}
		return nil
	}

	addr := transport.HTTPAddr
	if transport.RESTHTTP {
		httpSrv := buildAPIServer(cfg, db, mem, sess, skl, pw, continuitySvc, hostSession, logger)
		logger.Info("mnemos serve (http)", "version", version.Version, "addr", addr)
		return httpSrv.Serve(ctx, addr)
	}
	var hostPolicy func(context.Context, string) (access.Policy, bool, error)
	var bindSession func(context.Context, continuityflow.SessionBinding) (context.Context, error)
	if cfg.Access.Managed {
		hostInstance := ulid.Make().String()
		hostPolicy = localHostPolicy(ctx, serverProject(), hostInstance, cfg.Access)
		bindSession = func(bindCtx context.Context, binding continuityflow.SessionBinding) (context.Context, error) {
			return bindProvidedHostPolicy(bindCtx, db.Access(), hostPolicy, binding)
		}
	}
	stdioFlow := continuityflow.New(serveContinuityFlowConfig(cfg,
		continuity.New(continuity.Config{Store: db.Continuity()}), sess, pw, maintenance, bindSession))

	srvCfg := mcp.Config{
		Flow:           stdioFlow,
		Name:           "mnemos",
		Version:        version.Version,
		Profile:        cfg.MCP.Profile,
		FixedAgentID:   cfg.MCP.FixedAgentID,
		Memory:         mem,
		Native:         nativeIndex,
		Sessions:       sess,
		Skills:         skl,
		Touches:        db.Touches(),
		Prewarm:        pw,
		Cues:           memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
		Rumination:     rum,
		Logger:         logger,
		DefaultProject: serverProject(),
		HostPolicy:     hostPolicy,
	}
	if cfg.Access.Managed {
		srvCfg.Access = db.Access()
	}
	srv := mcp.NewServer(srvCfg)

	logger.Info("mnemos serve (stdio)", "version", version.Version, "db", storageLocation(cfg))
	if err := srv.ServeStdio(ctx); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// serveScopeCapabilities derives the scope capabilities each transport can
// actually authenticate. Unproven modes stay closed instead of advertising
// store support that the transport cannot enforce.
func serveScopeCapabilities(cfg config.Config, transport serveTransport, mcpHTTPMode bool, hostSession func(*http.Request) (access.Identity, bool, error)) memory.ScopeCapabilities {
	caps := memory.ScopeCapabilities{}
	switch {
	case mcpHTTPMode:
		// Fixed HTTP proves a server-side subject from the route and supports
		// in-project combined reads, but not an explicit per-task no-project
		// state; direct personal stays closed until a trusted host adapter
		// supplies that state.
		caps.Combined = true
		caps.GlobalPublication = true
	case transport.RESTHTTP:
		// REST HTTP only has a trusted identity when a host resolver is wired;
		// legacy REST (and managed config without a resolver) has no trusted
		// subject for scoped or global operations.
		if hostSession != nil {
			caps.Combined = true
			caps.GlobalPublication = true
		}
	case cfg.Access.Managed:
		// Managed stdio sessions are host-bound with an explicit project.
		caps.Combined = true
		caps.GlobalPublication = true
	case cfg.MCP.FixedAgentID != "":
		// FixedAgentID proves a subject only and supports in-project combined
		// reads; it is not a per-task no-project confirmation, so direct
		// personal remains closed.
		caps.Combined = true
		caps.GlobalPublication = true
	}
	return caps
}

// serveContinuityFlowConfig keeps every serve transport on the same flow
// wiring, including the retrieval.mode=index title-index switch.
func serveContinuityFlowConfig(cfg config.Config, core continuityflow.Core, legacy continuityflow.LegacySessions, composer continuityflow.Composer, maintenance continuityflow.Maintenance, bindSession func(context.Context, continuityflow.SessionBinding) (context.Context, error)) continuityflow.Config {
	return continuityflow.Config{
		Core: core, LegacySessions: legacy, Composer: composer, Maintenance: maintenance,
		PrewarmMaxTokens: cfg.Search.PrewarmMaxTokens,
		ContinuityIndex:  cfg.Retrieval.Mode == "index",
		BindSession:      bindSession,
	}
}

func buildAPIServer(cfg config.Config, db *storage.DB, mem *memory.Service, sess *session.Service, skl *skills.Service, pw *prewarm.Service, flow *continuityflow.Service, hostSession func(*http.Request) (access.Identity, bool, error), logger *slog.Logger) *api.Server {
	apiCfg := api.Config{
		Flow:     flow,
		Memory:   mem,
		Sessions: sess,
		Skills:   skl,
		Touches:  db.Touches(),
		Prewarm:  pw,
		APIKey:   cfg.Server.APIKey,
		Logger:   logger,
		// The HTTP transport still renders storage_bytes from this callback;
		// the MCP surfaces no longer take one (they read memory.Stats.StorageBytes
		// instead), and that dead field is gone from mcp.Config.
		StorageSize: func() (int64, error) {
			if isPostgresStorage(cfg) {
				st, err := db.Observations().Stats(context.Background())
				return st.StorageBytes, err
			}
			fi, err := os.Stat(cfg.Storage.Path)
			if err != nil {
				return 0, err
			}
			return fi.Size(), nil
		},
	}
	// A configured host resolver or explicit managed mode opts into host-bound
	// authorization; an unconfigured independent client keeps the legacy API.
	if cfg.Access.Managed || hostSession != nil {
		apiCfg.Access = db.Access()
		apiCfg.HostSession = hostSession
	}
	return api.NewServer(apiCfg)
}

func localHostPolicy(ctx context.Context, project, hostInstance string, settings config.AccessConfig) func(context.Context, string) (access.Policy, bool, error) {
	root, err := os.Getwd()
	if err == nil {
		var workspace continuity.Workspace
		workspace, err = (continuity.LocalResolver{}).Resolve(ctx, root, "")
		if err != nil {
			workspace, err = (continuity.LocalResolver{}).Resolve(ctx, root, root)
		}
		if err == nil {
			root = workspace.Key
		} else {
			root = ""
		}
	}
	return func(_ context.Context, sessionID string) (access.Policy, bool, error) {
		if project == "" || root == "" || hostInstance == "" || sessionID == "" {
			return access.Policy{}, false, fmt.Errorf("mcp: local host scope unavailable")
		}
		writer := settings.WriterID
		if writer == "" {
			writer = "default"
		}
		return access.Policy{
			Identity: access.Identity{HostID: "mnemos-local", SubjectID: "default", ProjectID: project, WorkspaceID: root, HostInstance: hostInstance, SessionID: sessionID},
			Mode:     access.Mode(settings.Mode), WriterID: writer,
			Recall: settings.Recall, Inject: settings.Inject, Capture: settings.Capture, Touch: settings.Touch,
		}, true, nil
	}
}

// serverProject names the repository knowledge project writes default to.
// Home and filesystem roots carry no implicit project.
func serverProject() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	home, _ := os.UserHomeDir()
	return projectFromDir(cwd, home)
}

// projectFromDir is serverProject's filesystem-backed core.
func projectFromDir(dir, home string) string {
	return project.Resolve("", dir, home)
}
