package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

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
	fs := newCommandFlagSet("serve")
	httpAddr := fs.String("http", "", "start HTTP server on ADDR instead of stdio (e.g. :8080)")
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

	addr := *httpAddr
	if addr != "" || cfg.Server.Transport == "http" {
		if addr == "" {
			addr = cfg.Server.HTTPAddr
		}
		httpSrv := api.NewServer(api.Config{
			Flow:     continuitySvc,
			Access:   db.Access(),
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
		})
		logger.Info("mnemos serve (http)", "version", version.Version, "addr", addr)
		return httpSrv.Serve(ctx, addr)
	}
	hostInstance := ulid.Make().String()
	hostPolicy := localHostPolicy(ctx, serverProject(), hostInstance, cfg.Access)
	stdioFlow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sess,
		Composer: pw, Maintenance: maintenance, PrewarmMaxTokens: cfg.Search.PrewarmMaxTokens,
		BindSession: func(bindCtx context.Context, binding continuityflow.SessionBinding) (context.Context, error) {
			return bindProvidedHostPolicy(bindCtx, db.Access(), hostPolicy, binding)
		},
	})

	srv := mcp.NewServer(mcp.Config{
		Flow:           stdioFlow,
		Access:         db.Access(),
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
		HostPolicy:     hostPolicy,
	})

	logger.Info("mnemos serve (stdio)", "version", version.Version, "db", cfg.Storage.Path)
	if err := srv.ServeStdio(ctx); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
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
			Mode: access.Mode(settings.Mode), WriterID: writer,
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
