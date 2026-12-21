// Package api exposes the Mnemos services over HTTP for multi-agent and
// remote setups. The transport is a thin adapter — every handler
// delegates to a service method. Business logic stays in internal/memory,
// internal/session, and internal/skills.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"golang.org/x/sync/errgroup"
)

// Server owns the HTTP handler tree.
type Server struct {
	mem         *memory.Service
	sess        *session.Service
	skill       *skills.Service
	touches     memory.TouchStore
	prewarm     *prewarm.Service
	log         *slog.Logger
	apiKey      string
	storageSize func() (int64, error)
	continuity  *continuityflow.Service
	flow        *continuityflow.Service
	access      access.Repository
	hostSession func(*http.Request) (identity access.Identity, trusted bool, err error)
}

// Config bundles dependencies. APIKey is optional; when empty, auth is off.
type Config struct {
	Memory      *memory.Service
	Sessions    *session.Service
	Skills      *skills.Service
	Touches     memory.TouchStore
	Prewarm     *prewarm.Service
	Logger      *slog.Logger
	APIKey      string
	StorageSize func() (int64, error)
	// Continuity enables the explicit versioned session-progress endpoints.
	Continuity *continuityflow.Service
	// Flow is the unified task-session/context entry point. Continuity remains
	// a compatibility alias for existing server constructors.
	Flow *continuityflow.Service
	// HostSession must return the complete identity from authenticated host
	// state, never request fields. A configured resolver fails closed when it
	// cannot prove an exact session binding.
	Access      access.Repository
	HostSession func(*http.Request) (identity access.Identity, trusted bool, err error)
}

// NewServer wires a Config into an HTTP server.
func NewServer(cfg Config) *Server {
	if cfg.Flow == nil {
		cfg.Flow = cfg.Continuity
	}
	if cfg.Flow == nil && cfg.Sessions != nil {
		cfg.Flow = continuityflow.New(continuityflow.Config{LegacySessions: cfg.Sessions, Composer: cfg.Prewarm})
	}
	if cfg.Continuity == nil && cfg.Flow != nil && cfg.Flow.SupportsContinuity() {
		cfg.Continuity = cfg.Flow
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Server{
		mem:         cfg.Memory,
		sess:        cfg.Sessions,
		skill:       cfg.Skills,
		touches:     cfg.Touches,
		prewarm:     cfg.Prewarm,
		log:         cfg.Logger,
		apiKey:      cfg.APIKey,
		storageSize: cfg.StorageSize,
		continuity:  cfg.Continuity,
		flow:        cfg.Flow,
		access:      cfg.Access,
		hostSession: cfg.HostSession,
	}
}

// Handler returns an http.Handler with all routes registered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /v1/capabilities", s.capabilities)
	s.registerContinuity(mux)

	// Observations ---------------------------------------------------
	mux.Handle("POST /v1/observations", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.SaveInput) (int, *memory.SaveResult, error) {
			res, err := s.mem.Save(r.Context(), in)
			return http.StatusCreated, res, err
		}))
	mux.Handle("GET /v1/observations/{id}", pathOnly(
		http.StatusInternalServerError, memory.ErrNotFound,
		func(r *http.Request) (int, *memory.Observation, error) {
			o, err := s.mem.Get(r.Context(), r.PathValue("id"))
			return http.StatusOK, o, err
		}))
	mux.Handle("DELETE /v1/observations/{id}", pathOnly(
		http.StatusInternalServerError, memory.ErrNotFound,
		func(r *http.Request) (int, struct{}, error) {
			return http.StatusNoContent, struct{}{}, s.mem.Delete(r.Context(), r.PathValue("id"))
		}))
	mux.Handle("POST /v1/observations/{id}/pin", jsonIn(
		http.StatusBadRequest, memory.ErrNotFound,
		func(r *http.Request, in pinRequest) (int, *memory.Observation, error) {
			o, err := s.mem.Pin(r.Context(), r.PathValue("id"), in.Pinned)
			return http.StatusOK, o, err
		}))

	// Bounded reading delegates visibility, budgets and measurement to memory.
	mux.Handle("POST /v1/observations/batch", scopedRead(s.mem.GetMany))
	mux.HandleFunc("POST /v1/observations/{id}/evidence/check", s.evidenceCheck)
	mux.Handle("POST /v1/observations/neighborhood", scopedRead(s.mem.Neighborhood))

	// Search / context / link ----------------------------------------
	mux.Handle("POST /v1/search", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.SearchInput) (int, map[string]any, error) {
			out, err := s.mem.SearchOutcome(r.Context(), in)
			response := map[string]any{"results": out.Results, "retrieval_mode": string(out.Mode)}
			if out.LowConfidenceReason != "" {
				response["low_confidence"] = out.LowConfidence
				response["low_confidence_reason"] = out.LowConfidenceReason
			}
			return http.StatusOK, response, err
		}))
	mux.Handle("POST /v1/context", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.ContextInput) (int, *memory.ContextBlock, error) {
			block, err := s.mem.Context(r.Context(), in)
			return http.StatusOK, block, err
		}))
	mux.Handle("POST /v1/link", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in linkRequest) (int, map[string]any, error) {
			err := s.mem.Link(r.Context(), in.SourceID, in.TargetID, memory.LinkType(in.LinkType))
			return http.StatusOK, map[string]any{"ok": err == nil}, err
		}))

	// Sessions -------------------------------------------------------
	mux.Handle("POST /v1/sessions", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in session.OpenInput) (int, map[string]any, error) {
			if identity, bound := access.IdentityFromContext(r.Context()); bound {
				if (in.AgentID != "" && in.AgentID != identity.SubjectID) || (in.Project != "" && in.Project != identity.ProjectID) {
					return 0, nil, access.ErrDenied
				}
				sess, err := s.sess.Get(r.Context(), identity.SessionID)
				if err != nil || sess.AgentID != identity.SubjectID || sess.Project != identity.ProjectID {
					return 0, nil, access.ErrDenied
				}
				return http.StatusOK, map[string]any{"session_id": sess.ID, "started_at": sess.StartedAt}, nil
			}
			var sessID string
			var startedAt time.Time
			var block *prewarm.Block
			if s.flow == nil {
				return 0, nil, fmt.Errorf("api: task-session flow unavailable")
			}
			started, err := s.flow.Start(r.Context(), continuityflow.TaskSessionInput{
				AgentID: in.AgentID, Project: in.Project, Goal: in.Goal,
			})
			if err != nil {
				return 0, nil, err
			}
			if started.Receipt.LegacySession == nil {
				return 0, nil, fmt.Errorf("api: legacy session receipt unavailable")
			}
			sessID = started.Receipt.LegacySession.ID
			startedAt = started.Receipt.LegacySession.StartedAt
			block = started.LegacyBlock
			out := map[string]any{"session_id": sessID, "started_at": startedAt}
			if block != nil {
				out["prewarm"] = block
			}
			return http.StatusCreated, out, nil
		}))
	mux.Handle("POST /v1/sessions/{id}/close", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in sessionCloseRequest) (int, map[string]any, error) {
			if identity, bound := access.IdentityFromContext(r.Context()); bound && r.PathValue("id") != identity.SessionID {
				return 0, nil, access.ErrDenied
			}
			status := session.Status(in.Status)
			if status == "" {
				status = session.StatusOK
			}
			closeInput := session.CloseInput{
				ID: r.PathValue("id"), Summary: in.Summary, Reflection: in.Reflection,
				Status: status, OutcomeTags: in.OutcomeTags,
			}
			var err error
			if s.flow == nil {
				err = fmt.Errorf("api: task-session flow unavailable")
			} else {
				err = s.flow.End(r.Context(), closeInput)
			}
			return http.StatusOK, map[string]any{"ok": err == nil}, err
		}))

	// Skills ---------------------------------------------------------
	mux.Handle("POST /v1/skills", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in skills.SaveInput) (int, *skills.Skill, error) {
			sk, err := s.skill.Save(r.Context(), in)
			return http.StatusCreated, sk, err
		}))
	mux.Handle("POST /v1/skills/match", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in skills.MatchInput) (int, map[string]any, error) {
			matches, err := s.skill.Match(r.Context(), in)
			return http.StatusOK, map[string]any{"matches": matches}, err
		}))

	// Agent supercharge ---------------------------------------------
	mux.Handle("POST /v1/correct", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in correctRequest) (int, *memory.SaveResult, error) {
			content := fmt.Sprintf("**Tried:** %s\n\n**Wrong because:** %s\n\n**Fix:** %s",
				in.Tried, in.WrongBecause, in.Fix)
			res, err := s.mem.Save(r.Context(), memory.SaveInput{
				Scope: memory.Scope(in.Scope),
				Title: in.Title, Content: content, Type: memory.TypeCorrection,
				Tags: in.Tags, Project: in.Project, AgentID: in.AgentID,
				SessionID: in.SessionID, EventKey: in.EventKey, Importance: 8, Pinned: in.Pinned,
			})
			return http.StatusCreated, res, err
		}))
	mux.Handle("POST /v1/convention", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in conventionRequest) (int, *memory.SaveResult, error) {
			content := in.Rule
			if in.Example != "" {
				content += "\n\nExample:\n" + in.Example
			}
			res, err := s.mem.Save(r.Context(), memory.SaveInput{
				Scope: memory.Scope(in.Scope),
				Title: in.Title, Content: content, Type: memory.TypeConvention,
				Tags: in.Tags, Project: in.Project, AgentID: in.AgentID,
				EventKey: in.EventKey, Importance: 8, Rationale: in.Rationale, Pinned: in.Pinned,
			})
			return http.StatusCreated, res, err
		}))
	mux.Handle("POST /v1/touch", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.TouchInput) (int, map[string]any, error) {
			if s.touches == nil {
				return 0, nil, errors.New("touch store not wired")
			}
			var err error
			in.AgentID, in.Project, err = access.Scope(r.Context(), in.AgentID, in.Project, access.Touch)
			if err != nil {
				return 0, nil, err
			}
			if id, ok := access.IdentityFromContext(r.Context()); ok {
				in.SessionID = id.SessionID
			}
			err = s.touches.Record(r.Context(), in)
			return http.StatusCreated, map[string]any{"ok": err == nil}, err
		}))

	// Global publications (explicit approval workflow) ----------------
	mux.Handle("POST /v1/global/publications", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in globalPublicationRequest) (int, map[string]any, error) {
			if in.ApplicableProject == nil {
				return 0, nil, fmt.Errorf("applicable_project is required (use empty string explicitly for a no-project audience)")
			}
			input := memory.GlobalPublicationInput{
				ObservationID: in.ObservationID, Project: in.Project,
				AudienceSubject: in.AudienceSubject, ApplicableProject: *in.ApplicableProject,
				ValidUntil: in.ValidUntil, EventKey: in.EventKey, Reason: in.Reason,
			}
			g, replayed, err := s.mem.ApplyGlobalPublication(r.Context(), input)
			return http.StatusCreated, map[string]any{"grant": g, "replayed": replayed}, err
		}))
	mux.Handle("GET /v1/global/publications", pathOnly(
		http.StatusInternalServerError, nil,
		func(r *http.Request) (int, []memory.GlobalGrant, error) {
			grants, err := s.mem.ListGlobalPublications(r.Context())
			return http.StatusOK, grants, err
		}))
	mux.Handle("POST /v1/global/publications/{id}/approve", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.GlobalApprovalInput) (int, map[string]any, error) {
			in.GrantID = r.PathValue("id")
			g, replayed, err := s.mem.ApproveGlobalPublication(r.Context(), in)
			return http.StatusOK, map[string]any{"grant": g, "replayed": replayed}, err
		}))
	mux.Handle("POST /v1/global/publications/{id}/revoke", jsonIn(
		http.StatusBadRequest, nil,
		func(r *http.Request, in memory.GlobalApprovalInput) (int, map[string]any, error) {
			in.GrantID = r.PathValue("id")
			g, replayed, err := s.mem.RevokeGlobalPublication(r.Context(), in)
			return http.StatusOK, map[string]any{"grant": g, "replayed": replayed}, err
		}))

	// Stats ----------------------------------------------------------
	mux.Handle("GET /v1/stats", pathOnly(
		http.StatusInternalServerError, nil,
		func(r *http.Request) (int, map[string]any, error) {
			if access.Bound(r.Context()) {
				return 0, nil, access.ErrDenied
			}
			st, err := s.mem.Stats(r.Context())
			if err != nil {
				return 0, nil, err
			}
			out := map[string]any{
				"observations":      st.Observations,
				"live_observations": st.LiveObservations,
				"sessions":          st.Sessions,
				"skills":            st.Skills,
				"top_tags":          st.TopTags,
				"recent_sessions":   st.RecentSessions,
				"embedding":         map[string]any{"enabled": s.mem.HybridEnabled()},
				"write_stats":       st.WriteStats,
			}
			if s.storageSize != nil {
				if size, err := s.storageSize(); err == nil {
					out["storage_bytes"] = size
				}
			}
			return http.StatusOK, out, nil
		}))

	return s.withAuth(s.withAccess(s.withLogging(mux)))
}

func (s *Server) withAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.mem != nil {
			r = r.WithContext(s.mem.ReadContext(r.Context()))
		}
		if r.URL.Path == "/healthz" || r.URL.Path == "/v1/capabilities" || r.URL.Path == "/v1/continuity/capabilities" {
			next.ServeHTTP(w, r)
			return
		}
		if s.hostSession == nil {
			if s.access != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "trusted host session required"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		identity, trusted, err := s.hostSession(r)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "host session unavailable"})
			return
		}
		if !trusted || identity.SessionID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "trusted host session required"})
			return
		}
		if s.access == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "session scope unavailable"})
			return
		}
		policy, err := s.access.Policy(r.Context(), identity.SessionID)
		if err != nil || policy.Identity != identity {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "session scope unavailable"})
			return
		}
		effective, err := access.Resolve(policy, access.RequestScope{SubjectID: identity.SubjectID, ProjectID: identity.ProjectID})
		if err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "session scope unavailable"})
			return
		}
		r = r.WithContext(access.WithEffective(r.Context(), effective))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// capabilities reports which parts of the mcp-memory-spec this store satisfies
// right now. Unauthenticated by design: capability discovery is negotiation
// that precedes auth, and the document exposes only which features are live,
// nothing sensitive.
func (s *Server) capabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.mem.Capabilities())
}

// Serve runs the HTTP server until ctx is cancelled. Uses errgroup to
// coordinate the listener goroutine and the context-driven shutdown.
func (s *Server) Serve(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		s.log.Info("http listen", "addr", addr)
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	g.Go(func() error {
		<-gctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	})
	return g.Wait()
}

// Request payloads ------------------------------------------------------

type globalPublicationRequest struct {
	ObservationID     string    `json:"observation_id"`
	Project           string    `json:"project"`
	AudienceSubject   string    `json:"audience_subject"`
	ApplicableProject *string   `json:"applicable_project"`
	ValidUntil        time.Time `json:"valid_until"`
	EventKey          string    `json:"event_key"`
	Reason            string    `json:"reason"`
}

type pinRequest struct {
	Pinned bool `json:"pinned"`
}

type linkRequest struct {
	SourceID string `json:"source_id"`
	TargetID string `json:"target_id"`
	LinkType string `json:"link_type"`
}

type sessionCloseRequest struct {
	Summary     string   `json:"summary"`
	Reflection  string   `json:"reflection"`
	Status      string   `json:"status"`
	OutcomeTags []string `json:"outcome_tags"`
}

type correctRequest struct {
	Title          string   `json:"title"`
	Tried          string   `json:"tried"`
	WrongBecause   string   `json:"wrong_because"`
	Fix            string   `json:"fix"`
	TriggerContext string   `json:"trigger_context"`
	Tags           []string `json:"tags"`
	Project        string   `json:"project"`
	AgentID        string   `json:"agent_id"`
	SessionID      string   `json:"session_id"`
	EventKey       string   `json:"event_key,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	Pinned         bool     `json:"pinned"`
}

type conventionRequest struct {
	Title     string   `json:"title"`
	Rule      string   `json:"rule"`
	Rationale string   `json:"rationale"`
	Example   string   `json:"example"`
	Project   string   `json:"project"`
	Tags      []string `json:"tags"`
	AgentID   string   `json:"agent_id"`
	EventKey  string   `json:"event_key,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	Pinned    bool     `json:"pinned"`
}
