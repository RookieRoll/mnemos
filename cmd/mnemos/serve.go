package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/api"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/injection"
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

func runServeWithHost(ctx context.Context, args []string, hostSession func(*http.Request) (access.Identity, bool, error)) error {
	fs := newCommandFlagSet("serve")
	httpAddr := fs.String("http", "", "start HTTP server on ADDR instead of stdio (e.g. :8080)")
	mcpHTTPAddrFlag := fs.String("mcp-http", "", "start the Streamable HTTP MCP server on loopback ADDR (default 127.0.0.1:18765 when enabled by config)")
	cfgPath := fs.String("config", "", "path to config file")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	if fs.NArg() != 0 {
		return usageErrorf("unexpected positional arguments")
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "config" })
	path, err := selectConfigPath(ctx, *cfgPath, explicit)
	if err != nil {
		return err
	}
	if explicit {
		ctx = config.ContextWithPath(ctx, path)
	}
	cfg, err := loadOperationConfig(ctx)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	mcpHTTPAddr := *mcpHTTPAddrFlag
	if mcpHTTPAddr == "" && cfg.MCPHTTP.Enabled {
		mcpHTTPAddr = cfg.MCPHTTP.ListenAddr
	}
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

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	db, err := storage.Open(ctx, cfg.Storage.Path)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer db.Close()

	embedder := selectEmbedder(ctx, cfg.Embedding)
	logger.Info("embedding", "provider", embedder.Model(), "dim", embedder.Dimension())

	injLog := injection.NewLogger(db.Injections(), nil)
	mem := memory.NewService(memoryServiceConfig(cfg.Search, db.Observations(), embedder, injLog))
	sess := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	rum := newRumination(cfg, db, skl)
	var nativeIndex *native.Service
	if cfg.NativeMemory.Enabled {
		nativeIndex = native.NewService(native.Config{Store: db.Native(), Roots: []string{cfg.NativeMemory.Root}})
	}
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(),
		Sessions:     db.Sessions(),
		Skills:       db.Skills(),
		Touches:      db.Touches(),
		Rumination:   rum,
		Injections:   injLog,
		Decisions:    delivery.NewRecorder(db.Deliveries(), nil),
		MaxTokens:    cfg.Search.PrewarmMaxTokens,
	})
	maintenance, err := newMaintenanceRuntime(cfg, db, mem, skl, rum, db.Sessions(), db.Injections(), logger)
	if err != nil {
		return fmt.Errorf("build maintenance runtime: %w", err)
	}
	continuitySvc := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sess,
		Composer: pw, Maintenance: maintenance,
		PrewarmMaxTokens: cfg.Search.PrewarmMaxTokens,
	})

	if mcpHTTPMode {
		baseCfg := mcp.Config{
			Flow:           continuitySvc,
			Name:           "mnemos",
			Version:        version.Version,
			Profile:        cfg.MCP.Profile,
			Memory:         mem,
			Native:         nativeIndex,
			Sessions:       sess,
			Skills:         skl,
			Touches:        db.Touches(),
			Prewarm:        pw,
			Rumination:     rum,
			Logger:         logger,
			DefaultProject: serverProject(),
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
			"session_timeout", mcpHTTPSessionTimeout.String(),
			"db", cfg.Storage.Path)
		if err := httpMCP.Serve(ctx); err != nil {
			return fmt.Errorf("serve mcp-http: %w", err)
		}
		return nil
	}

	addr := *httpAddr
	if addr != "" || cfg.Server.Transport == "http" {
		if addr == "" {
			addr = cfg.Server.HTTPAddr
		}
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
	stdioFlow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sess,
		Composer: pw, Maintenance: maintenance, PrewarmMaxTokens: cfg.Search.PrewarmMaxTokens,
		BindSession: bindSession,
	})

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
		Rumination:     rum,
		Logger:         logger,
		DefaultProject: serverProject(),
		HostPolicy:     hostPolicy,
	}
	if cfg.Access.Managed {
		srvCfg.Access = db.Access()
	}
	srv := mcp.NewServer(srvCfg)

	logger.Info("mnemos serve (stdio)", "version", version.Version, "db", cfg.Storage.Path)
	if err := srv.ServeStdio(ctx); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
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
