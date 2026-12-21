package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/embedding"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func runContinuity(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "capabilities" {
		// Deliberately precedes config.Load, storage.Open and provider selection.
		return writeContinuityJSON(map[string]any{"protocol_version": 1, "supported": true})
	}
	if len(args) == 0 {
		return continuityUsage(fmt.Errorf("%w: expected capabilities, open, checkpoint or context", continuity.ErrValidation))
	}
	if args[0] != "open" && args[0] != "checkpoint" && args[0] != "context" {
		return continuityUsage(fmt.Errorf("%w: unknown continuity command", continuity.ErrUnsupported))
	}
	fs := newCommandFlagSet("continuity " + args[0])
	payload := fs.String("payload", "", "explicit continuity v1 JSON request (maximum 32 KiB)")
	configPath := fs.String("config", "", "path to config file")
	if err := parseFlags(fs, args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return continuityUsage(fmt.Errorf("%w: invalid flags: %v", continuity.ErrValidation, err))
	}
	if fs.NArg() != 0 {
		return continuityUsage(fmt.Errorf("%w: unexpected arguments", continuity.ErrValidation))
	}
	var open continuity.OpenInput
	var checkpoint continuity.CheckpointInput
	var read continuity.ContextInput
	var target any
	switch args[0] {
	case "open":
		target = &open
	case "checkpoint":
		target = &checkpoint
	case "context":
		target = &read
	}
	if err := continuity.DecodeJSON([]byte(*payload), target); err != nil {
		// A payload the v1 decoder rejects is the caller's mistake, not a store
		// failure: answer in the envelope and exit with the usage status.
		return continuityUsage(err)
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "config" })
	path, err := selectConfigPath(ctx, *configPath, explicit)
	if err != nil {
		return continuityCLIError(err)
	}
	if explicit {
		ctx = config.ContextWithPath(ctx, path)
	}
	cfg, err := loadOperationConfig(ctx)
	if err != nil {
		return continuityCLIError(err)
	}
	binding, managed, bindErr := managedHostBinding(ctx, cfg)
	if managed && bindErr != nil {
		return continuityCLIError(bindErr)
	}
	db, err := openStorageDB(ctx, cfg)
	if err != nil {
		return continuityCLIError(err)
	}
	defer db.Close()
	// A progress-only call must not probe or initialize an embedding provider.
	core := continuity.New(continuity.Config{Store: db.Continuity()})
	injections := injection.NewLogger(db.Injections(), nil)
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(),
		Touches: db.Touches(), Injections: injections, MaxTokens: cfg.Search.PrewarmMaxTokens,
		Decisions:    delivery.NewRecorder(db.Deliveries(), nil),
		Verification: memoryVerificationConfig(cfg.Verification),
	})
	legacySessions := session.NewService(session.Config{Store: db.Sessions()})
	flowConfig := continuityflow.Config{
		Core: core, LegacySessions: legacySessions, Composer: pw,
		PrewarmMaxTokens: cfg.Search.PrewarmMaxTokens,
		ContinuityIndex:  cfg.Retrieval.Mode == "index",
	}
	if managed && args[0] == "open" {
		if binding.Policy == nil {
			return continuityCLIError(fmt.Errorf("trusted host policy provider unavailable: %w", access.ErrDenied))
		}
		flowConfig.BindSession = newHostPolicyBinder(db.Access(), binding.Policy)
	}
	if args[0] == "open" {
		skl := skills.NewService(skills.Config{Store: db.Skills()})
		mem := memory.NewService(memoryServiceConfigWithVerification(cfg.Search, cfg.Verification, db.Observations(), embedding.NewNoop(), injections))
		rum := newRumination(cfg, db, skl)
		if maintenance, buildErr := newMaintenanceRuntime(cfg, db, mem, skl, rum, db.Sessions(), db.Injections(), slog.Default()); buildErr == nil {
			flowConfig.Maintenance = maintenance
		}
	}
	flow := continuityflow.New(flowConfig)
	var out any
	switch args[0] {
	case "open":
		out, err = flow.Open(ctx, open)
		if err == nil && managed {
			result := out.(*continuityflow.OpenResult)
			effective, found, loadErr := access.LoadEffective(ctx, db.Access(), result.SessionID, result.AgentID, result.Project)
			if loadErr != nil || !found || effective.Identity.WorkspaceID != result.WorkspaceKey {
				return continuityCLIError(access.ErrDenied)
			}
		}
	case "checkpoint":
		if managed {
			var identity access.Identity
			ctx, identity, err = bindManagedContinuity(ctx, db, legacySessions, binding, checkpoint.AgentID, checkpoint.SessionID, checkpoint.CWD, checkpoint.WorkspaceRoot)
			if err == nil {
				checkpoint.AgentID = identity.SubjectID
				out, err = flow.Checkpoint(ctx, checkpoint)
			}
		} else {
			out, err = flow.Checkpoint(ctx, checkpoint)
		}
	case "context":
		if managed {
			var identity access.Identity
			ctx, identity, err = bindManagedContinuity(ctx, db, legacySessions, binding, read.AgentID, read.SessionID, read.CWD, read.WorkspaceRoot)
			if err == nil {
				if _, _, capErr := access.Scope(ctx, "", "", access.Recall); capErr != nil {
					err = capErr
				} else {
					read.AgentID = identity.SubjectID
					out, err = flow.Context(ctx, read)
				}
			}
		} else {
			out, err = flow.Context(ctx, read)
		}
	}
	if err != nil {
		return continuityCLIError(err)
	}
	return writeContinuityJSON(out)
}

func writeContinuityJSON(out any) error {
	buf, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("continuity: encode result: %w", err)
	}
	_, err = os.Stdout.Write(buf)
	if err != nil {
		return fmt.Errorf("continuity: write result: %w", err)
	}
	return nil
}

// continuityUsage writes the continuity v1 error envelope and classifies the
// outcome as a usage error. dispatch then exits 2 without printing prose on
// top of the machine-readable body, the same way maintenanceJSONError keeps a
// written response clean for exit 1.
func continuityUsage(err error) error {
	return quietUsageError(continuityCLIError(err))
}

func continuityCLIError(err error) error {
	code := continuity.ErrorCode(err)
	if errors.Is(err, access.ErrDenied) {
		code = "denied"
	}
	body := map[string]any{"protocol_version": 1, "code": code, "error": continuityPublicError(err)}
	var detail *continuity.Error
	if errors.As(err, &detail) && detail.CurrentRevision != nil {
		body["current_revision"] = *detail.CurrentRevision
	}
	_ = writeContinuityJSON(body)
	return fmt.Errorf("continuity: %s", code)
}

func bindManagedContinuity(ctx context.Context, db *storage.DB, sessions *session.Service, binding trustedHostBinding, agentID, sessionID, cwd, workspaceRoot string) (context.Context, access.Identity, error) {
	if strings.TrimSpace(cwd) == "" {
		return ctx, access.Identity{}, access.ErrDenied
	}
	boundCtx, scope, err := loadBoundCLIScope(ctx, db, sessions, binding, sessionID, "", cwd)
	if err != nil {
		return ctx, access.Identity{}, err
	}
	if workspaceRoot != "" {
		workspace, err := (continuity.LocalResolver{}).Resolve(ctx, cwd, workspaceRoot)
		if err != nil || workspace.Key != scope.Effective.Identity.WorkspaceID {
			return ctx, access.Identity{}, access.ErrDenied
		}
	}
	if agentID != "" && agentID != scope.Effective.Identity.SubjectID {
		return ctx, access.Identity{}, access.ErrDenied
	}
	return boundCtx, scope.Effective.Identity, nil
}

func continuityPublicError(err error) string {
	var detail *continuity.Error
	if errors.As(err, &detail) {
		return detail.Message
	}
	// Storage and decoder errors can contain submitted text or local paths.
	// Public failures report categories; detailed bodies are never logged.
	return "continuity request failed: " + continuity.ErrorCode(err)
}
