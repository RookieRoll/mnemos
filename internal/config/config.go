// Package config loads Mnemos configuration from a TOML file with sensible
// defaults. The config is entirely optional — every field has a default,
// the file is auto-created on first run, and Mnemos works out of the box.
package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the fully-resolved Mnemos configuration.
type Config struct {
	Storage           StorageConfig           `toml:"storage"`
	Search            SearchConfig            `toml:"search"`
	Retrieval         RetrievalConfig         `toml:"retrieval"`
	Experiment        ExperimentConfig        `toml:"experiment"`
	NativeMemory      NativeMemoryConfig      `toml:"native_memory"`
	Server            ServerConfig            `toml:"server"`
	MCP               MCPConfig               `toml:"mcp"`
	MCPHTTP           MCPHTTPConfig           `toml:"mcp_http"`
	Access            AccessConfig            `toml:"access"`
	Maintenance       MaintenanceConfig       `toml:"maintenance"`
	Embedding         EmbeddingConfig         `toml:"embedding"`
	Vault             VaultConfig             `toml:"vault"`
	Dream             DreamConfig             `toml:"dream"`
	Rumination        RuminationConfig        `toml:"rumination"`
	Integration       IntegrationConfig       `toml:"integration"`
	Continuity        ContinuityConfig        `toml:"continuity"`
	Clients           ClientsConfig           `toml:"clients"`
	Diagnostics       DiagnosticsConfig       `toml:"diagnostics"`
	Verification      VerificationConfig      `toml:"verification"`
	GlobalPublication GlobalPublicationConfig `toml:"global_publication"`
}

// StorageConfig controls the storage backend and connection pool. SQLite is
// the default; PostgreSQL activates when Driver is "postgres".
type StorageConfig struct {
	Path            string `toml:"path"`
	Driver          string `toml:"driver"`
	DSN             string `toml:"dsn"`
	MaxOpenConns    int    `toml:"max_open_conns"`
	MaxIdleConns    int    `toml:"max_idle_conns"`
	ConnMaxLifetime string `toml:"conn_max_lifetime"`
	ConnectTimeout  string `toml:"connect_timeout"`
	PGTrgm          bool   `toml:"pg_trgm"`
}

// SearchConfig tunes retrieval and ranking.
type SearchConfig struct {
	DecayRate        float64 `toml:"decay_rate"`
	DefaultLimit     int     `toml:"default_limit"`
	MaxContextTokens int     `toml:"max_context_tokens"`
	PrewarmMaxTokens int     `toml:"prewarm_max_tokens"`
	HybridAlpha      float64 `toml:"hybrid_alpha"`
	NearDupWindow    string  `toml:"near_dup_window"` // duration; 0s disables near-duplicate folding
	// LowConfidenceThreshold abstains (returns no results) when the best
	// retrieval score falls below this composite-score floor. Zero disables
	// abstention and preserves legacy behavior.
	LowConfidenceThreshold float64 `toml:"low_confidence_threshold"`
	// UtilityEnabled opts into the experimental bounded utility multiplier
	// on same-relevance search hits. False keeps legacy ranking untouched.
	UtilityEnabled bool `toml:"utility_enabled"`
	// RerankEnabled opts into the in-process lexical reranker for the final
	// authorized result window. False (default) keeps legacy ordering and
	// adds no extra allocations to SearchOutcome.
	RerankEnabled bool `toml:"rerank_enabled"`
}

// RetrievalConfig selects the automatic memory delivery mode.
type RetrievalConfig struct {
	Mode string `toml:"mode"` // "push" (default) or "index"
}

// ExperimentConfig opts into a versioned push/index comparison. Raw input
// collection remains independently disabled unless a field is enabled.
type ExperimentConfig struct {
	Enabled         bool   `toml:"enabled"`
	Start           string `toml:"start"`   // RFC3339 statistical window start
	Version         string `toml:"version"` // delivery policy and scoring version
	CollectPrompts  bool   `toml:"collect_prompts"`
	CollectCommands bool   `toml:"collect_commands"`
	CollectPaths    bool   `toml:"collect_paths"`
	Retention       string `toml:"retention"` // positive Go duration
	ExportPath      string `toml:"export_path"`
}

// NativeMemoryConfig opts into a read-only index of a configured Claude root.
type NativeMemoryConfig struct {
	Enabled bool   `toml:"enabled"`
	Root    string `toml:"root"`
}

// IntegrationConfig controls automatic hooks without disabling explicit tools.
type IntegrationConfig struct {
	Disabled bool `toml:"disabled"`
}

// ContinuityConfig controls automatic shared-session startup in agent adapters.
// Workspace roots remain explicit invocation context, never a global setting.
type ContinuityConfig struct {
	Enabled bool `toml:"enabled"`
}

// ClientsConfig overrides conventional client paths for installation and doctor.
// Empty paths use the current operating-system user's conventional locations.
type ClientsConfig struct {
	ClaudeConfigDir         string `toml:"claude_config_dir"`
	PiAgentDir              string `toml:"pi_agent_dir"`
	ClaudeDesktopConfigPath string `toml:"claude_desktop_config_path"`
}

// DiagnosticsConfig controls bounded, read-only diagnostic operations.
type DiagnosticsConfig struct {
	Workspaces WorkspaceDiagnosticsConfig `toml:"workspaces"`
}

// WorkspaceDiagnosticsConfig bounds workspace metadata and filesystem probes.
type WorkspaceDiagnosticsConfig struct {
	MaxRoots      int    `toml:"max_roots"`
	MaxCandidates int    `toml:"max_candidates"`
	Timeout       string `toml:"timeout"`
}

// MCPConfig selects the fixed MCP tool profile and optional standalone stdio agent identity.
type MCPConfig struct {
	Profile      string `toml:"profile"`
	FixedAgentID string `toml:"fixed_agent_id"`
}

// MCPHTTPConfig configures the loopback Streamable HTTP MCP transport. An
// empty AllowedAgents list enables dynamic /mcp/<Bot ID> routing for any valid
// readable Bot ID; a non-empty list restricts routing to those identities.
type MCPHTTPConfig struct {
	Enabled        bool     `toml:"enabled"`
	ListenAddr     string   `toml:"listen_addr"`
	AllowedAgents  []string `toml:"allowed_agents"`
	SessionTimeout string   `toml:"session_timeout"` // positive Go duration, e.g. "30m"
}

// VerificationConfig controls independent cross-Bot verification of
// observation promotions. Disabled by default so existing deployments keep
// their legacy sharing semantics until explicitly opted in.
type VerificationConfig struct {
	Enabled bool `toml:"enabled"`
	// RequireForNewSharing makes a matching approved verification event the
	// only basis for sharing a curated formal record; self-declared
	// user+curated saves no longer enter shared reads while it is on.
	RequireForNewSharing bool `toml:"require_for_new_sharing"`
	// Reviewers authorizes reviewer agent IDs per project. Roles are never
	// read from request payloads.
	Reviewers map[string][]string `toml:"reviewers"`
}

// GlobalPublicationConfig independently controls global publication approval,
// revocation, and listing scope. It is deliberately separate from verification
// reviewers: verification authority never grants publication authority.
type GlobalPublicationConfig struct {
	Enabled   bool                `toml:"enabled"`
	Approvers map[string][]string `toml:"approvers"`
}

// AccessConfig sets independent capabilities for newly host-bound sessions.
type AccessConfig struct {
	Managed  bool   `toml:"managed"`
	Mode     string `toml:"mode"` // closed | read_only | read_write
	WriterID string `toml:"writer_id"`
	Recall   bool   `toml:"recall"`
	Inject   bool   `toml:"inject"`
	Capture  bool   `toml:"capture"`
	Touch    bool   `toml:"touch"`
}

// MaintenanceConfig controls opportunity and explicit dream maintenance.
type MaintenanceConfig struct {
	Enabled         bool          `toml:"enabled"`
	Interval        time.Duration `toml:"interval"`
	MaxPassDuration time.Duration `toml:"max_pass_duration"`
	LeaseDuration   time.Duration `toml:"lease_duration"`
	RenewInterval   time.Duration `toml:"renew_interval"`
}

// ServerConfig controls transport selection.
type ServerConfig struct {
	Transport string `toml:"transport"` // "stdio" or "http"
	HTTPAddr  string `toml:"http_addr"`
	APIKey    string `toml:"api_key"`
}

// EmbeddingConfig selects the embedding provider.
type EmbeddingConfig struct {
	Provider  string `toml:"provider"` // "auto" | "ollama" | "openai" | "none"
	Model     string `toml:"model"`
	Dimension int    `toml:"dimension"`
	BaseURL   string `toml:"base_url"`
	APIKey    string `toml:"api_key"`
}

// VaultConfig controls Obsidian vault export.
type VaultConfig struct {
	Enabled       bool   `toml:"enabled"`
	Path          string `toml:"path"`
	WatchInterval string `toml:"watch_interval"` // e.g. "5m"
}

// DreamConfig controls the consolidation daemon.
type DreamConfig struct {
	Interval    string `toml:"interval"` // e.g. "6h"; empty = off
	StaleDays   int    `toml:"stale_days"`
	DecayAmount int    `toml:"decay_amount"`
}

// RuminationConfig controls threshold-breach detection. Enabled by default
// so the dream pass starts flagging weak skills on its first run without
// additional user setup. Thresholds are conservative by design — the
// intent is to fire on statistically meaningful patterns, not on noise.
type RuminationConfig struct {
	Enabled                 bool    `toml:"enabled"`
	SkillEffectivenessFloor float64 `toml:"skill_effectiveness_floor"` // below this effectiveness → rumination candidate
	SkillMinUses            int     `toml:"skill_min_uses"`            // must have been used at least this many times first
	StaleSkillDays          int     `toml:"stale_skill_days"`          // skills untouched this many days and underperforming → candidate
	StaleSkillFloor         float64 `toml:"stale_skill_floor"`         // staleness triggers when effectiveness is below this
	CorrectionRepeatN       int     `toml:"correction_repeat_n"`       // N corrections on a topic *after* a matching skill was promoted → candidate
	ContradictionThreshold  int     `toml:"contradiction_threshold"`   // min contradicts-links against a target before it becomes a candidate (default 1)
	StaleRawDays            int     `toml:"stale_raw_days"`            // raw-tier observations unpromoted this many days → candidate (default 14)
	RawPromote              string  `toml:"raw_promote"`               // "auto" (default) lets stale raw observations become candidates; "never" closes that path
}

// Accepted values for RuminationConfig.RawPromote. Loading rejects every
// other value instead of falling back to the default: a typo in a
// noise-reduction switch must not be invisible.
const (
	// RawPromoteAuto lets raw-tier observations age into stale-raw rumination
	// candidates that get enqueued into the stale-raw queue. It is the default
	// and preserves the behaviour that predates the switch.
	RawPromoteAuto = "auto"
	// RawPromoteNever closes the raw→promote path: raw-tier observations never
	// enter the stale-raw candidate queue. The other rumination monitors keep
	// detecting exactly as before.
	RawPromoteNever = "never"
)

// Default returns the baked-in defaults — what you get on first run.
func Default() Config {
	return Config{
		Storage: StorageConfig{
			Path: defaultDBPath(), Driver: "sqlite",
			MaxOpenConns: 8, MaxIdleConns: 2,
			ConnMaxLifetime: "30m", ConnectTimeout: "5s", PGTrgm: true,
		},
		Search: SearchConfig{
			DecayRate:        0.05,
			DefaultLimit:     20,
			MaxContextTokens: 2000,
			PrewarmMaxTokens: 500,
			HybridAlpha:      0.5,
			NearDupWindow:    "24h",
		},
		Retrieval:  RetrievalConfig{Mode: "push"},
		Experiment: ExperimentConfig{Retention: "720h"},
		Server: ServerConfig{
			Transport: "stdio",
			HTTPAddr:  ":8080",
		},
		MCP: MCPConfig{Profile: "core"},
		MCPHTTP: MCPHTTPConfig{
			ListenAddr:     DefaultMCPHTTPListenAddr,
			SessionTimeout: DefaultMCPHTTPSessionTimeout,
		},
		Access: AccessConfig{Mode: "read_write", Recall: true, Inject: true, Capture: true, Touch: true},
		Maintenance: MaintenanceConfig{
			Enabled: true, Interval: 24 * time.Hour,
			MaxPassDuration: 5 * time.Second, LeaseDuration: 15 * time.Second,
			RenewInterval: 2 * time.Second,
		},
		Embedding: EmbeddingConfig{
			Provider:  "auto",
			Model:     "nomic-embed-text",
			Dimension: 768,
		},
		Vault: VaultConfig{
			Enabled:       false,
			Path:          defaultVaultPath(),
			WatchInterval: "5m",
		},
		Dream: DreamConfig{
			Interval:    "",
			StaleDays:   30,
			DecayAmount: 1,
		},
		Rumination: RuminationConfig{
			Enabled:                 true,
			SkillEffectivenessFloor: 0.3,
			SkillMinUses:            10,
			StaleSkillDays:          90,
			StaleSkillFloor:         0.5,
			CorrectionRepeatN:       3,
			ContradictionThreshold:  1,
			StaleRawDays:            14,
			RawPromote:              RawPromoteAuto,
		},
		Diagnostics: DiagnosticsConfig{Workspaces: WorkspaceDiagnosticsConfig{
			MaxRoots: 1000, MaxCandidates: 200, Timeout: "10s",
		}},
	}
}

// Load reads config from path, applies defaults for any missing fields,
// expands ~ in paths, and validates. If path does not exist, the default
// config is written to it and returned.
func Load(path string) (Config, error) {
	return load(path, true)
}

// LoadReadOnly reads and validates existing configuration without creating files.
// Missing files return an error wrapping os.ErrNotExist, including the default.
func LoadReadOnly(path string) (Config, error) {
	return load(path, false)
}

func load(path string, create bool) (Config, error) {
	cfg := Default()

	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if !create {
			return cfg, fmt.Errorf("config: stat %s: %w", path, err)
		}
		if err := ensureDir(filepath.Dir(path)); err != nil {
			return cfg, err
		}
		if err := write(path, cfg); err != nil {
			return cfg, fmt.Errorf("write default config: %w", err)
		}
	} else if err != nil {
		return cfg, fmt.Errorf("stat config: %w", err)
	} else {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return cfg, fmt.Errorf("decode %s: %w", path, err)
		}
	}

	applyDefaults(&cfg)
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return cfg, fmt.Errorf("config: resolve directory: %w", err)
	}
	resolve := func(p string) string {
		p = expandHome(p)
		if p != "" && !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		return p
	}
	if strings.TrimSpace(cfg.Storage.Driver) == "" {
		cfg.Storage.Driver = "sqlite"
	}
	cfg.Storage.Driver = strings.ToLower(strings.TrimSpace(cfg.Storage.Driver))
	cfg.Storage.Path = resolve(cfg.Storage.Path)
	cfg.Vault.Path = resolve(cfg.Vault.Path)
	cfg.Clients.ClaudeConfigDir = resolve(cfg.Clients.ClaudeConfigDir)
	cfg.Clients.PiAgentDir = resolve(cfg.Clients.PiAgentDir)
	cfg.Clients.ClaudeDesktopConfigPath = resolve(cfg.Clients.ClaudeDesktopConfigPath)
	cfg.NativeMemory.Root = resolve(cfg.NativeMemory.Root)
	cfg.Experiment.ExportPath = resolve(cfg.Experiment.ExportPath)

	if err := validate(cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

type pathContextKey struct{}

// ContextWithPath carries an explicit config selector without process globals.
func ContextWithPath(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, pathContextKey{}, path)
}

// HasExplicitPath reports whether this operation selected its config explicitly.
func HasExplicitPath(ctx context.Context) bool {
	p, ok := ctx.Value(pathContextKey{}).(string)
	return ok && p != ""
}

// PathFromContext returns the explicit selector or the conventional default.
func PathFromContext(ctx context.Context) string {
	if p, ok := ctx.Value(pathContextKey{}).(string); ok && p != "" {
		return p
	}
	return DefaultPath()
}

// DefaultPath returns the conventional config location (~/.mnemos/config.toml).
// Product environment variables never change application configuration.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mnemos.toml"
	}
	return filepath.Join(home, ".mnemos", "config.toml")
}

func defaultDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mnemos.db"
	}
	return filepath.Join(home, ".mnemos", "mnemos.db")
}

func defaultVaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mnemos-vault"
	}
	return filepath.Join(home, ".mnemos", "vault")
}

func expandHome(p string) string {
	if p == "" || p[0] != '~' {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[1:])
}

func ensureDir(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

func write(path string, cfg Config) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(cfg)
}

// DefaultMCPHTTPListenAddr is the loopback-only default Streamable HTTP MCP address.
const DefaultMCPHTTPListenAddr = "127.0.0.1:18765"

// DefaultMCPHTTPSessionTimeout is the idle transport-session timeout for the
// stateful Streamable HTTP MCP endpoint.
const DefaultMCPHTTPSessionTimeout = "30m"

func applyDefaults(cfg *Config) {
	d := Default()
	if cfg.Storage.Driver == "" {
		cfg.Storage.Driver = d.Storage.Driver
	}
	if cfg.Storage.Path == "" && cfg.Storage.Driver != "postgres" {
		cfg.Storage.Path = d.Storage.Path
	}
	if cfg.Storage.MaxOpenConns == 0 {
		cfg.Storage.MaxOpenConns = d.Storage.MaxOpenConns
	}
	if cfg.Storage.MaxIdleConns == 0 {
		cfg.Storage.MaxIdleConns = d.Storage.MaxIdleConns
	}
	if cfg.Storage.ConnMaxLifetime == "" {
		cfg.Storage.ConnMaxLifetime = d.Storage.ConnMaxLifetime
	}
	if cfg.Storage.ConnectTimeout == "" {
		cfg.Storage.ConnectTimeout = d.Storage.ConnectTimeout
	}
	if cfg.Search.DecayRate == 0 {
		cfg.Search.DecayRate = d.Search.DecayRate
	}
	if cfg.Search.DefaultLimit == 0 {
		cfg.Search.DefaultLimit = d.Search.DefaultLimit
	}
	if cfg.Search.MaxContextTokens == 0 {
		cfg.Search.MaxContextTokens = d.Search.MaxContextTokens
	}
	if cfg.Search.PrewarmMaxTokens == 0 {
		cfg.Search.PrewarmMaxTokens = d.Search.PrewarmMaxTokens
	}
	// Load starts from Default, so zero is the explicit pure-vector weight,
	// not an absent value to replace here.
	if cfg.Server.Transport == "" {
		cfg.Server.Transport = d.Server.Transport
	}
	if cfg.Server.HTTPAddr == "" {
		cfg.Server.HTTPAddr = d.Server.HTTPAddr
	}
	if cfg.MCPHTTP.ListenAddr == "" {
		cfg.MCPHTTP.ListenAddr = d.MCPHTTP.ListenAddr
	}
	if cfg.MCPHTTP.SessionTimeout == "" {
		cfg.MCPHTTP.SessionTimeout = d.MCPHTTP.SessionTimeout
	}
	if cfg.MCPHTTP.AllowedAgents == nil {
		cfg.MCPHTTP.AllowedAgents = d.MCPHTTP.AllowedAgents
	}
	if cfg.Access.Mode == "" {
		cfg.Access.Mode = d.Access.Mode
	}
	if cfg.Embedding.Provider == "" {
		cfg.Embedding.Provider = d.Embedding.Provider
	}
	if cfg.Embedding.Model == "" {
		cfg.Embedding.Model = d.Embedding.Model
	}
	if cfg.Embedding.Dimension == 0 {
		cfg.Embedding.Dimension = d.Embedding.Dimension
	}
	if cfg.Vault.Path == "" {
		cfg.Vault.Path = d.Vault.Path
	}
	if cfg.Vault.WatchInterval == "" {
		cfg.Vault.WatchInterval = d.Vault.WatchInterval
	}
	if cfg.Dream.StaleDays == 0 {
		cfg.Dream.StaleDays = d.Dream.StaleDays
	}
	if cfg.Dream.DecayAmount == 0 {
		cfg.Dream.DecayAmount = d.Dream.DecayAmount
	}
	if cfg.Rumination.SkillEffectivenessFloor == 0 {
		cfg.Rumination.SkillEffectivenessFloor = d.Rumination.SkillEffectivenessFloor
	}
	if cfg.Rumination.SkillMinUses == 0 {
		cfg.Rumination.SkillMinUses = d.Rumination.SkillMinUses
	}
	if cfg.Rumination.StaleSkillDays == 0 {
		cfg.Rumination.StaleSkillDays = d.Rumination.StaleSkillDays
	}
	if cfg.Rumination.StaleSkillFloor == 0 {
		cfg.Rumination.StaleSkillFloor = d.Rumination.StaleSkillFloor
	}
	if cfg.Rumination.CorrectionRepeatN == 0 {
		cfg.Rumination.CorrectionRepeatN = d.Rumination.CorrectionRepeatN
	}
	if cfg.Rumination.ContradictionThreshold == 0 {
		cfg.Rumination.ContradictionThreshold = d.Rumination.ContradictionThreshold
	}
	if cfg.Rumination.StaleRawDays == 0 {
		cfg.Rumination.StaleRawDays = d.Rumination.StaleRawDays
	}
	// raw_promote is deliberately not defaulted here: Load starts from Default,
	// so an absent key is already auto, while an explicit empty string is a
	// typo that validate must reject rather than silently accept.
	if cfg.Diagnostics.Workspaces.MaxRoots == 0 {
		cfg.Diagnostics.Workspaces.MaxRoots = d.Diagnostics.Workspaces.MaxRoots
	}
	if cfg.Diagnostics.Workspaces.MaxCandidates == 0 {
		cfg.Diagnostics.Workspaces.MaxCandidates = d.Diagnostics.Workspaces.MaxCandidates
	}
	if cfg.Diagnostics.Workspaces.Timeout == "" {
		cfg.Diagnostics.Workspaces.Timeout = d.Diagnostics.Workspaces.Timeout
	}
}

func validate(cfg Config) error {
	switch cfg.Access.Mode {
	case "closed", "read_only", "read_write":
	default:
		return fmt.Errorf("config: access.mode must be 'closed', 'read_only', or 'read_write', got %q", cfg.Access.Mode)
	}
	switch cfg.Retrieval.Mode {
	case "push", "index":
	default:
		return fmt.Errorf("config: retrieval.mode must be 'push' or 'index', got %q", cfg.Retrieval.Mode)
	}
	if cfg.NativeMemory.Enabled && cfg.NativeMemory.Root == "" {
		return errors.New("config: native_memory.root is required when enabled")
	}
	if cfg.Experiment.Enabled {
		if cfg.Experiment.Version == "" {
			return errors.New("config: experiment.version is required when enabled")
		}
		if _, err := time.Parse(time.RFC3339, cfg.Experiment.Start); err != nil {
			return fmt.Errorf("config: experiment.start must be RFC3339 when enabled: %w", err)
		}
	}
	if retention, err := time.ParseDuration(cfg.Experiment.Retention); err != nil || retention <= 0 {
		return fmt.Errorf("config: experiment.retention must be a positive duration, got %q", cfg.Experiment.Retention)
	}
	if (cfg.Experiment.CollectPrompts || cfg.Experiment.CollectCommands || cfg.Experiment.CollectPaths) && cfg.Experiment.ExportPath == "" {
		return errors.New("config: experiment.export_path is required for raw input collection")
	}
	if (cfg.Experiment.CollectPrompts || cfg.Experiment.CollectCommands || cfg.Experiment.CollectPaths) && !cfg.Experiment.Enabled {
		return errors.New("config: experiment.enabled is required for raw input collection")
	}
	switch cfg.Storage.Driver {
	case "", "sqlite":
		if cfg.Storage.Path == "" {
			return errors.New("config: storage.path is empty")
		}
	case "postgres":
	default:
		return fmt.Errorf("config: storage.driver must be 'sqlite' or 'postgres', got %q", cfg.Storage.Driver)
	}
	if cfg.Storage.MaxOpenConns <= 0 {
		return errors.New("config: storage.max_open_conns must be positive")
	}
	if cfg.Storage.MaxIdleConns < 0 || cfg.Storage.MaxIdleConns > cfg.Storage.MaxOpenConns {
		return errors.New("config: storage.max_idle_conns must be between 0 and max_open_conns")
	}
	if lifetime, err := time.ParseDuration(cfg.Storage.ConnMaxLifetime); err != nil || lifetime <= 0 {
		return fmt.Errorf("config: storage.conn_max_lifetime must be a positive duration, got %q", cfg.Storage.ConnMaxLifetime)
	}
	if timeout, err := time.ParseDuration(cfg.Storage.ConnectTimeout); err != nil || timeout <= 0 {
		return fmt.Errorf("config: storage.connect_timeout must be a positive duration, got %q", cfg.Storage.ConnectTimeout)
	}
	if window, err := time.ParseDuration(cfg.Search.NearDupWindow); err != nil || window < 0 {
		return fmt.Errorf("config: search.near_dup_window must be a non-negative duration, got %q", cfg.Search.NearDupWindow)
	}
	switch cfg.Server.Transport {
	case "stdio", "http":
	default:
		return fmt.Errorf("config: server.transport must be 'stdio' or 'http', got %q", cfg.Server.Transport)
	}
	switch cfg.MCP.Profile {
	case "core", "maintenance":
	default:
		return fmt.Errorf("config: mcp.profile must be 'core' or 'maintenance', got %q", cfg.MCP.Profile)
	}
	if cfg.Access.Managed && cfg.MCP.FixedAgentID != "" {
		return errors.New("config: mcp.fixed_agent_id cannot be set with access.managed = true")
	}
	if err := validateMCPHTTP(cfg.MCPHTTP); err != nil {
		return err
	}
	if err := validateVerification(cfg.Verification); err != nil {
		return err
	}
	if err := validateGlobalPublication(cfg.GlobalPublication); err != nil {
		return err
	}
	if cfg.Maintenance.Interval <= 0 || cfg.Maintenance.MaxPassDuration <= 0 || cfg.Maintenance.LeaseDuration <= 0 || cfg.Maintenance.RenewInterval <= 0 {
		return errors.New("config: maintenance durations must be positive")
	}
	if cfg.Maintenance.MaxPassDuration >= cfg.Maintenance.LeaseDuration {
		return errors.New("config: maintenance.max_pass_duration must be shorter than maintenance.lease_duration")
	}
	if cfg.Maintenance.RenewInterval >= cfg.Maintenance.LeaseDuration {
		return errors.New("config: maintenance.renew_interval must be shorter than maintenance.lease_duration")
	}
	if cfg.Maintenance.MaxPassDuration > 5*time.Minute {
		return errors.New("config: maintenance.max_pass_duration must be <= 5m")
	}
	if cfg.Maintenance.LeaseDuration > 10*time.Minute {
		return errors.New("config: maintenance.lease_duration must be <= 10m")
	}
	if cfg.Search.DefaultLimit < 1 {
		return errors.New("config: search.default_limit must be >= 1")
	}
	if cfg.Search.MaxContextTokens < 100 {
		return errors.New("config: search.max_context_tokens must be >= 100")
	}
	if cfg.Search.PrewarmMaxTokens < 100 {
		return errors.New("config: search.prewarm_max_tokens must be >= 100")
	}
	if cfg.Diagnostics.Workspaces.MaxRoots < 1 || cfg.Diagnostics.Workspaces.MaxCandidates < 1 {
		return errors.New("config: diagnostics.workspaces limits must be >= 1")
	}
	if timeout, err := time.ParseDuration(cfg.Diagnostics.Workspaces.Timeout); err != nil || timeout <= 0 {
		return errors.New("config: diagnostics.workspaces.timeout must be a positive duration")
	}
	if cfg.Search.HybridAlpha < 0 || cfg.Search.HybridAlpha > 1 {
		return errors.New("config: search.hybrid_alpha must be in [0, 1]")
	}
	if cfg.Search.LowConfidenceThreshold < 0 {
		return errors.New("config: search.low_confidence_threshold must be >= 0")
	}
	switch cfg.Embedding.Provider {
	case "auto", "ollama", "openai", "none":
	default:
		return fmt.Errorf("config: embedding.provider must be auto|ollama|openai|none, got %q", cfg.Embedding.Provider)
	}
	if cfg.Rumination.SkillEffectivenessFloor < 0 || cfg.Rumination.SkillEffectivenessFloor > 1 {
		return errors.New("config: rumination.skill_effectiveness_floor must be in [0, 1]")
	}
	if cfg.Rumination.SkillMinUses < 1 {
		return errors.New("config: rumination.skill_min_uses must be >= 1")
	}
	switch cfg.Rumination.RawPromote {
	case RawPromoteAuto, RawPromoteNever:
	default:
		return fmt.Errorf("config: rumination.raw_promote must be '%s' or '%s', got %q", RawPromoteNever, RawPromoteAuto, cfg.Rumination.RawPromote)
	}
	return nil
}

func validateVerification(cfg VerificationConfig) error {
	for project, reviewers := range cfg.Reviewers {
		if strings.TrimSpace(project) == "" || strings.TrimSpace(project) != project {
			return fmt.Errorf("config: verification.reviewers has invalid project key %q", project)
		}
		seen := make(map[string]struct{}, len(reviewers))
		for _, reviewer := range reviewers {
			if strings.TrimSpace(reviewer) == "" || strings.TrimSpace(reviewer) != reviewer || len(reviewer) > 256 {
				return fmt.Errorf("config: verification.reviewers[%q] has invalid reviewer %q", project, reviewer)
			}
			if _, dup := seen[reviewer]; dup {
				return fmt.Errorf("config: verification.reviewers[%q] contains duplicate reviewer %q", project, reviewer)
			}
			seen[reviewer] = struct{}{}
		}
	}
	return nil
}

func validateGlobalPublication(cfg GlobalPublicationConfig) error {
	for project, approvers := range cfg.Approvers {
		if strings.TrimSpace(project) == "" || strings.TrimSpace(project) != project {
			return fmt.Errorf("config: global_publication.approvers has invalid project key %q", project)
		}
		seen := make(map[string]struct{}, len(approvers))
		for _, approver := range approvers {
			if strings.TrimSpace(approver) == "" || strings.TrimSpace(approver) != approver || len(approver) > 256 {
				return fmt.Errorf("config: global_publication.approvers[%q] has invalid approver %q", project, approver)
			}
			if _, dup := seen[approver]; dup {
				return fmt.Errorf("config: global_publication.approvers[%q] contains duplicate approver %q", project, approver)
			}
			seen[approver] = struct{}{}
		}
	}
	return nil
}

func validateMCPHTTP(cfg MCPHTTPConfig) error {
	if cfg.ListenAddr != "" {
		host, port, err := net.SplitHostPort(cfg.ListenAddr)
		if err != nil {
			return fmt.Errorf("config: mcp_http.listen_addr must be host:port: %w", err)
		}
		if host != "127.0.0.1" && host != "0.0.0.0" {
			return fmt.Errorf("config: mcp_http.listen_addr must bind 127.0.0.1 or 0.0.0.0, got %q", host)
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("config: mcp_http.listen_addr has invalid port %q", port)
		}
	}
	if cfg.SessionTimeout != "" {
		d, err := time.ParseDuration(cfg.SessionTimeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("config: mcp_http.session_timeout must be a positive duration, got %q", cfg.SessionTimeout)
		}
	}
	seen := make(map[string]struct{}, len(cfg.AllowedAgents))
	for _, id := range cfg.AllowedAgents {
		if !isValidAgentID(id) {
			return fmt.Errorf("config: mcp_http.allowed_agents contains invalid Bot ID %q", id)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("config: mcp_http.allowed_agents contains duplicate Bot ID %q", id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// isValidAgentID accepts readable lowercase Bot IDs: 1..64 characters,
// lowercase ASCII letters/digits first, then letters/digits/'-'/'_'. It
// rejects empty, "default", uppercase, spaces, slashes and dots.
func isValidAgentID(id string) bool {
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
