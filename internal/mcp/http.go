package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/session"
	"golang.org/x/sync/errgroup"
)

// DefaultMCPHTTPListenAddr is the loopback-only default listen address for the
// Streamable HTTP MCP transport.
const DefaultMCPHTTPListenAddr = "127.0.0.1:18765"

// DefaultMCPHTTPSessionTimeout is the default idle timeout for stateful HTTP
// MCP transport sessions.
const DefaultMCPHTTPSessionTimeout = 30 * time.Minute

// HTTPConfig configures the loopback Streamable HTTP MCP transport. Base
// supplies the shared services; its FixedAgentID is ignored and replaced with
// each registered Bot ID so concurrent requests never share mutable identity.
type HTTPConfig struct {
	Base           Config
	AllowedAgents  []string
	ListenAddr     string
	SessionTimeout time.Duration
	Logger         *slog.Logger
	// HealthCheck reports database connectivity for GET /healthz. Required.
	HealthCheck func(context.Context) error
	// OpenBacklog optionally exposes unclosed business sessions on /healthz.
	OpenBacklog func(context.Context) (session.OpenBacklog, error)
}

// HTTPServer routes /mcp/<Bot ID> to an independent fixed-identity MCP
// server and stateful StreamableHTTPHandler. Every unregistered, empty,
// default, or malformed path fails closed with HTTP 404.
type HTTPServer struct {
	cfg      HTTPConfig
	logger   *slog.Logger
	allowed  []string
	handlers map[string]*mcpsdk.StreamableHTTPHandler
}

// NewHTTPServer validates the allowlist and builds one fixed-identity MCP
// server plus stateful StreamableHTTPHandler per registered Bot ID. All
// identities share the same service pointers from cfg.Base.
func NewHTTPServer(cfg HTTPConfig) (*HTTPServer, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = DefaultMCPHTTPListenAddr
	}
	if err := ValidateLoopbackAddr(cfg.ListenAddr); err != nil {
		return nil, err
	}
	if cfg.SessionTimeout <= 0 {
		return nil, fmt.Errorf("mcp: http session timeout must be positive, got %s", cfg.SessionTimeout)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HealthCheck == nil {
		return nil, errors.New("mcp: http health check is required")
	}
	if cfg.Base.Access != nil {
		return nil, errors.New("mcp: http fixed identities do not support managed access")
	}
	if len(cfg.AllowedAgents) == 0 {
		return nil, errors.New("mcp: http allowed agents must not be empty")
	}
	if cfg.Base.Version == "" {
		cfg.Base.Version = "dev"
	}

	seen := make(map[string]struct{}, len(cfg.AllowedAgents))
	allowed := make([]string, 0, len(cfg.AllowedAgents))
	handlers := make(map[string]*mcpsdk.StreamableHTTPHandler, len(cfg.AllowedAgents))
	for _, id := range cfg.AllowedAgents {
		if !validAgentID(id) {
			return nil, fmt.Errorf("mcp: http allowed agent %q is not a valid readable Bot ID", id)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("mcp: http allowed agent %q is duplicated", id)
		}
		seen[id] = struct{}{}
		allowed = append(allowed, id)

		// Per-identity Config copy: FixedAgentID is set once at construction
		// and never mutated when requests arrive on another identity's path.
		base := cfg.Base
		base.FixedAgentID = id
		base.Logger = cfg.Logger.With("agent_id", id)
		srv := NewServer(base)
		sdkServer := srv.SDK()
		handler := mcpsdk.NewStreamableHTTPHandler(
			func(*http.Request) *mcpsdk.Server { return sdkServer },
			&mcpsdk.StreamableHTTPOptions{
				Stateless:      false,
				SessionTimeout: cfg.SessionTimeout,
				Logger:         cfg.Logger,
			},
		)
		handlers[id] = handler
	}
	cfg.AllowedAgents = allowed
	return &HTTPServer{
		cfg:      cfg,
		logger:   cfg.Logger,
		allowed:  allowed,
		handlers: handlers,
	}, nil
}

// ValidateLoopbackAddr accepts only an explicit 127.0.0.1 host with a numeric
// port in 1..65535. Wildcard, hostname, and IPv6 listeners are rejected.
func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("mcp: invalid listen address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("mcp: listen address must bind loopback 127.0.0.1, got %q", host)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("mcp: invalid listen port %q", port)
	}
	return nil
}

// validAgentID accepts readable lowercase Bot IDs: 1..64 characters,
// lowercase ASCII letters/digits first, then letters/digits/'-'/'_'. It
// rejects empty, "default", uppercase, spaces, slashes and dots.
func validAgentID(id string) bool {
	if len(id) == 0 || len(id) > 64 || id == "default" {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		if i > 0 && (c == '-' || c == '_') {
			continue
		}
		return false
	}
	return true
}

// Identities returns the number of registered Bot IDs.
func (h *HTTPServer) Identities() int { return len(h.allowed) }

// AllowedAgents returns a copy of the registered Bot IDs in configuration order.
func (h *HTTPServer) AllowedAgents() []string {
	return append([]string(nil), h.allowed...)
}

// ServeHTTP routes only exact registered MCP paths and GET/HEAD /healthz.
func (h *HTTPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.logger.Debug("mcp http request", "method", r.Method, "path", r.URL.Path)
	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			drainRequestBody(w, r)
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		h.serveHealthz(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/mcp/") {
		id := strings.TrimPrefix(r.URL.Path, "/mcp/")
		if handler, ok := h.handlers[id]; ok {
			handler.ServeHTTP(w, r)
			return
		}
	}
	// Empty path, "default", unregistered Bot IDs, trailing slashes, extra path
	// segments and every unknown route share one fail-closed 404 response.
	// Drain a bounded body first so clients receive the 404 instead of a TCP
	// reset caused by closing a connection with unread request bytes.
	drainRequestBody(w, r)
	http.Error(w, "not found", http.StatusNotFound)
}

// drainRequestBody bounds both the drained bytes and the time a slow client can
// keep the handler (and graceful shutdown) waiting on an unread request body.
func drainRequestBody(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		return
	}
	if w != nil {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Second))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	_ = r.Body.Close()
	if w != nil {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}
}

type healthzResponse struct {
	Status               string `json:"status"`
	Version              string `json:"version"`
	Database             string `json:"database"`
	RegisteredIdentities int    `json:"registered_identities"`
	OpenSessions         *int   `json:"open_sessions,omitempty"`
	OldestOpenStartedAt  string `json:"oldest_open_session_started_at,omitempty"`
}

func (h *HTTPServer) serveHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	resp := healthzResponse{
		Status:               "ok",
		Version:              h.cfg.Base.Version,
		Database:             "ok",
		RegisteredIdentities: len(h.allowed),
	}
	status := http.StatusOK
	if err := h.cfg.HealthCheck(ctx); err != nil {
		status = http.StatusServiceUnavailable
		resp.Status = "degraded"
		resp.Database = "error"
	} else if h.cfg.OpenBacklog != nil {
		if backlog, err := h.cfg.OpenBacklog(ctx); err == nil {
			count := backlog.Count
			resp.OpenSessions = &count
			if !backlog.OldestStartedAt.IsZero() {
				resp.OldestOpenStartedAt = backlog.OldestStartedAt.UTC().Format(time.RFC3339)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// Serve runs the HTTP server until ctx is cancelled, then drains active
// requests with a bounded graceful shutdown before force-closing any remaining
// long-lived streams.
func (h *HTTPServer) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cleanup, err := watchStopTrigger(ctx, cancel); err != nil {
		h.logger.Warn("mcp http stop trigger unavailable", "err", err)
	} else {
		defer cleanup()
	}
	srv := &http.Server{
		Addr:              h.cfg.ListenAddr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		h.logger.Info("mcp http listen",
			"addr", h.cfg.ListenAddr,
			"identities", len(h.allowed),
			"session_timeout", h.cfg.SessionTimeout.String(),
			"version", h.cfg.Base.Version)
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mcp http: listen %s: %w", h.cfg.ListenAddr, err)
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.logger.Info("mcp http shutdown requested")
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
			h.logger.Warn("mcp http graceful shutdown timed out; active connections closed", "err", err)
		} else {
			h.logger.Info("mcp http graceful shutdown complete")
		}
		return nil
	})
	return g.Wait()
}
