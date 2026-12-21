// Package mcp wraps the official Model Context Protocol Go SDK
// (github.com/modelcontextprotocol/go-sdk) with Mnemos-specific tool and
// resource registrations. The heavy lifting — JSON-RPC framing, schema
// inference, transport plumbing — lives in the SDK; this package owns
// the mapping between MCP messages and Mnemos services.
package mcp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/rumination"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
)

// Server is the Mnemos MCP server. It is a thin wrapper around the SDK
// server, holding the service dependencies our tool handlers close over.
type Server struct {
	sdk             *mcpsdk.Server
	cfg             Config
	currentMu       sync.Mutex
	currentSessions map[*mcpsdk.ServerSession]string
	managedSessions map[*mcpsdk.ServerSession]bool
	startLocks      map[*mcpsdk.ServerSession]*sync.Mutex
}

// Config bundles the dependencies a Server needs. Every field except
// Name, Version, Logger, and Rumination is required.
type Config struct {
	Name    string
	Version string
	// Profile is fixed before construction and selects the startup tool set.
	Profile string
	// FixedAgentID supplies the standalone stdio default subject ownership.
	// Empty preserves the legacy independent-client behavior.
	FixedAgentID string
	// FixedHTTP marks the per-identity fixed HTTP transport. It enables
	// same-project shared reads, disables startup-directory default projects,
	// and lets verified session IDs recover their bound project after reconnect.
	FixedHTTP bool
	Memory    *memory.Service
	Native    *native.Service // optional, from an explicitly configured Claude root
	Sessions  *session.Service
	Skills    *skills.Service
	Touches   memory.TouchStore
	Prewarm   *prewarm.Service
	// Cues is optional only for servers that never receive action_context;
	// production serve wires it for both stdio and fixed HTTP MCP.
	Cues       *memory.CueService
	Rumination *rumination.Service // optional; enables the mnemos_ruminate_* tools
	Logger     *slog.Logger
	// DefaultProject is the project a write lands in when the tool call
	// names none. serve sets it to the basename of the directory it was
	// started in, which Claude Code and Codex both set to the project
	// root. Empty keeps such writes project-less.
	DefaultProject string
	// Continuity is optional; its explicit v1 operations never use legacy inference.
	Continuity *continuityflow.Service
	// Flow is the unified task-session/context entry point. Continuity is kept
	// as a source-compatible alias for existing server constructors.
	Flow *continuityflow.Service
	// Access persists grants for exact sessions. HostPolicy is invoked after
	// session creation and must derive policy from trusted host state.
	Access     access.Repository
	HostPolicy func(context.Context, string) (access.Policy, bool, error)
	// HostTask is an optional independent trusted callback invoked on every
	// tools/call and resources/read request after the transport has established
	// the trusted subject and server-side current task identifier. It receives
	// only those server-derived values (never request payload fields or
	// headers) and must return the verified task's project state or an error.
	// Missing, mismatched, expired, revoked, unknown or cross-task state fails
	// closed before the handler runs. A task cannot be reused across MCP
	// connections or after its transport session ends.
	HostTask func(ctx context.Context, subjectID, taskID string) (access.TrustedTask, error)
}

// NewServer constructs an MCP server with all Mnemos tools and resources
// registered. The server is ready to call Run/ServeStdio; no further
// registration is required.
func NewServer(cfg Config) *Server {
	if cfg.Profile == "" {
		cfg.Profile = "core"
	}
	if cfg.Flow == nil {
		cfg.Flow = cfg.Continuity
	}
	if cfg.Flow == nil && (cfg.Sessions != nil || cfg.Prewarm != nil) {
		flowCfg := continuityflow.Config{LegacySessions: cfg.Sessions, Composer: cfg.Prewarm}
		if cfg.Access != nil && cfg.HostPolicy != nil {
			flowCfg.BindSession = hostPolicyBinder(cfg.Access, cfg.HostPolicy)
		}
		cfg.Flow = continuityflow.New(flowCfg)
	}
	if cfg.Access != nil && cfg.HostPolicy != nil && cfg.Flow != nil && !cfg.Flow.BindsHostPolicy() {
		oldFlow := cfg.Flow
		cfg.Flow = oldFlow.WithBindSession(hostPolicyBinder(cfg.Access, cfg.HostPolicy))
		if cfg.Continuity == nil || cfg.Continuity == oldFlow {
			cfg.Continuity = cfg.Flow
		}
	}
	if cfg.Continuity == nil && cfg.Flow != nil && cfg.Flow.SupportsContinuity() {
		cfg.Continuity = cfg.Flow
	}
	if cfg.Name == "" {
		cfg.Name = "mnemos"
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	sdk := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    cfg.Name,
		Version: cfg.Version,
	}, nil)

	s := &Server{sdk: sdk, cfg: cfg, currentSessions: make(map[*mcpsdk.ServerSession]string), managedSessions: make(map[*mcpsdk.ServerSession]bool), startLocks: make(map[*mcpsdk.ServerSession]*sync.Mutex)}
	sdk.AddReceivingMiddleware(continuityValidationMiddleware)
	sdk.AddReceivingMiddleware(s.accessPolicyMiddleware)
	sdk.AddReceivingMiddleware(s.fixedAgentRequestMiddleware)
	s.registerTools()
	s.registerResources()
	return s
}

func hostPolicyBinder(repo access.Repository, provider func(context.Context, string) (access.Policy, bool, error)) func(context.Context, continuityflow.SessionBinding) (context.Context, error) {
	return func(bindCtx context.Context, binding continuityflow.SessionBinding) (context.Context, error) {
		policy, enabled, err := provider(bindCtx, binding.SessionID)
		if err != nil {
			return bindCtx, fmt.Errorf("mcp: resolve trusted host binding: %w", err)
		}
		if !enabled || !continuityflow.PolicyMatchesBinding(policy, binding) {
			return bindCtx, access.ErrDenied
		}
		if _, err := access.Resolve(policy, access.RequestScope{SubjectID: binding.SubjectID, ProjectID: binding.ProjectID}); err != nil {
			return bindCtx, err
		}
		if err := access.ProbePolicyRepository(bindCtx, repo); err != nil {
			return bindCtx, err
		}
		return continuityflow.WithValidatedPolicy(bindCtx, policy), nil
	}
}

// ServeStdio runs the server over the stdio transport until ctx is
// cancelled or the peer disconnects.
func (s *Server) ServeStdio(ctx context.Context) error {
	return s.sdk.Run(ctx, &mcpsdk.StdioTransport{})
}

// SDK returns the underlying SDK server. Useful for tests that need to
// wire an in-memory transport pair.
func (s *Server) SDK() *mcpsdk.Server { return s.sdk }

// bindCurrentSession records only a successful start on this MCP connection.
// A shared SDK server can serve several connections to the same project.
func (s *Server) bindCurrentSession(connection *mcpsdk.ServerSession, id string) error {
	if connection == nil {
		return fmt.Errorf("mcp: connection unavailable for session binding")
	}
	s.currentMu.Lock()
	existing, tracked := s.currentSessions[connection]
	if tracked && existing != id && s.cfg.Access != nil {
		s.currentMu.Unlock()
		return fmt.Errorf("mcp: connection already bound to a different session: %w", access.ErrDenied)
	}
	s.currentSessions[connection] = id
	if s.cfg.Access != nil {
		s.managedSessions[connection] = true
	}
	s.currentMu.Unlock()
	if !tracked {
		go func() {
			_ = connection.Wait()
			s.currentMu.Lock()
			delete(s.currentSessions, connection)
			delete(s.managedSessions, connection)
			s.currentMu.Unlock()
		}()
	}
	return nil
}

func (s *Server) managedSession(connection *mcpsdk.ServerSession) bool {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	return s.managedSessions[connection]
}

func (s *Server) currentSession(connection *mcpsdk.ServerSession) string {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	return s.currentSessions[connection]
}

func (s *Server) startLock(connection *mcpsdk.ServerSession) *sync.Mutex {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	if s.startLocks == nil {
		s.startLocks = make(map[*mcpsdk.ServerSession]*sync.Mutex)
	}
	lock := s.startLocks[connection]
	if lock == nil {
		lock = &sync.Mutex{}
		s.startLocks[connection] = lock
	}
	return lock
}

func (s *Server) clearCurrentSession(connection *mcpsdk.ServerSession, id string) {
	if connection == nil {
		return
	}
	s.currentMu.Lock()
	if s.currentSessions[connection] == id {
		delete(s.currentSessions, connection)
	}
	s.currentMu.Unlock()
}

func (s *Server) accessPolicyMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, request mcpsdk.Request) (mcpsdk.Result, error) {
		if s.cfg.Memory != nil {
			ctx = s.cfg.Memory.ReadContext(ctx)
		}
		var taskSession *mcpsdk.ServerSession
		var taskSessionID string
		var taskSkip bool
		if s.cfg.Access != nil && (method == "tools/call" || method == "resources/read") {
			switch req := request.(type) {
			case *mcpsdk.CallToolRequest:
				sessionID := s.currentSession(req.Session)
				if sessionID == "" {
					if s.managedSession(req.Session) || req.Params == nil || req.Params.Name != "mnemos_session_start" || s.cfg.HostPolicy == nil {
						return nil, fmt.Errorf("mcp: trusted bound session required")
					}
					// Fresh unmanaged connection provisioning a session: no
					// bound task state exists yet, so HostTask is not called
					// and any personal/no-project request stays closed.
					taskSkip = true
				} else {
					if req.Params != nil && req.Params.Name == "mnemos_session_start" {
						return nil, fmt.Errorf("mcp: connection already owns a session")
					}
					effective, found, err := access.LoadEffective(ctx, s.cfg.Access, sessionID, "", "")
					if err != nil || !found {
						return nil, fmt.Errorf("mcp: trusted bound session unavailable")
					}
					ctx = access.WithEffective(ctx, effective)
					taskSession = req.Session
					taskSessionID = sessionID
				}
			case *mcpsdk.ReadResourceRequest:
				sessionID := s.currentSession(req.Session)
				effective, found, err := access.LoadEffective(ctx, s.cfg.Access, sessionID, "", "")
				if err != nil || !found {
					return nil, fmt.Errorf("mcp: trusted bound session required for resources")
				}
				ctx = access.WithEffective(ctx, effective)
				taskSession = req.Session
				taskSessionID = sessionID
			}
		} else if s.cfg.HostTask != nil && (method == "tools/call" || method == "resources/read") {
			// Fixed transports bind HostTask to the original MCP transport
			// session id, never the business session id that session_start later
			// records in currentSessions. A missing transport id fails closed
			// below. Managed stdio keeps its registered business session id.
			switch req := request.(type) {
			case *mcpsdk.CallToolRequest:
				taskSession = req.Session
				if taskSession != nil {
					taskSessionID = taskSession.ID()
				}
			case *mcpsdk.ReadResourceRequest:
				taskSession = req.Session
				if taskSession != nil {
					taskSessionID = taskSession.ID()
				}
			}
		}
		if s.cfg.HostTask != nil && (method == "tools/call" || method == "resources/read") && !taskSkip {
			subject := s.hostTaskSubject(ctx)
			taskID := taskSessionID
			if taskID == "" && s.fixedAgentEnabled() && taskSession != nil {
				taskID = taskSession.ID()
			}
			if subject == "" || taskID == "" {
				return nil, fmt.Errorf("mcp: trusted task binding required: %w", access.ErrDenied)
			}
			task, err := s.cfg.HostTask(ctx, subject, taskID)
			if err != nil {
				return nil, fmt.Errorf("mcp: trusted task unavailable: %w", err)
			}
			if err := s.validateHostTask(ctx, subject, task); err != nil {
				return nil, err
			}
			ctx = access.WithTrustedTask(ctx, task)
		}
		return next(ctx, method, request)
	}
}

// hostTaskSubject returns only server-established identity: an effective
// policy subject wins, else a configured fixed transport identity. Request
// payload labels are never consulted.
func (s *Server) hostTaskSubject(ctx context.Context) string {
	if identity, ok := access.IdentityFromContext(ctx); ok && strings.TrimSpace(identity.SubjectID) != "" {
		return identity.SubjectID
	}
	if s.fixedAgentEnabled() {
		return s.cfg.FixedAgentID
	}
	return ""
}

// validateHostTask rejects unknown or mismatched task state. Project-bound
// policy identity requires an explicit bound project equal to the identity;
// fixed transports may attach explicit bound or explicit no-project tasks,
// with project match enforced by handlers. Handlers still validate the
// requested scope against the attached task state.
func (s *Server) validateHostTask(ctx context.Context, subject string, task access.TrustedTask) error {
	if strings.TrimSpace(task.SubjectID) != subject {
		return fmt.Errorf("mcp: trusted task subject mismatch: %w", access.ErrDenied)
	}
	if err := access.ValidateTrustedTask(access.WithTrustedTask(ctx, task)); err != nil {
		return fmt.Errorf("mcp: invalid trusted task state: %w", access.ErrDenied)
	}
	if identity, ok := access.IdentityFromContext(ctx); ok {
		if task.Project != access.TaskProjectExplicitBound || task.ProjectID != identity.ProjectID {
			return fmt.Errorf("mcp: trusted task project conflicts with policy identity: %w", access.ErrDenied)
		}
	}
	return nil
}

func (s *Server) provisionHostPolicy(ctx context.Context, connection *mcpsdk.ServerSession, sessionID string) error {
	if s.cfg.HostPolicy == nil {
		return nil
	}
	policy, enabled, err := s.cfg.HostPolicy(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("mcp: resolve host memory policy: %w", err)
	}
	if !enabled {
		if s.cfg.Access != nil {
			return fmt.Errorf("mcp: managed connection policy is unavailable")
		}
		return nil
	}
	if s.cfg.Access == nil {
		return fmt.Errorf("mcp: host memory policy requires an access repository")
	}
	if policy.Identity.SessionID != sessionID {
		return fmt.Errorf("mcp: host policy session identity mismatch")
	}
	if s.cfg.Sessions == nil {
		return fmt.Errorf("mcp: session store unavailable for host binding")
	}
	sess, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil || sess.AgentID != policy.Identity.SubjectID || sess.Project != policy.Identity.ProjectID {
		return fmt.Errorf("mcp: host policy does not match the opened session")
	}
	if _, err := access.Resolve(policy, access.RequestScope{}); err != nil {
		return fmt.Errorf("mcp: invalid host memory policy: %w", err)
	}
	if err := s.cfg.Access.SavePolicy(ctx, policy); err != nil {
		return fmt.Errorf("mcp: persist host memory policy: %w", err)
	}
	return s.bindCurrentSession(connection, sessionID)
}
