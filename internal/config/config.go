package config

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

type Config struct {
	OTLPHTTPPort    int    `mapstructure:"otlp-http-port"`
	OTLPGRPCPort    int    `mapstructure:"otlp-grpc-port"`
	APIPort         int    `mapstructure:"api-port"`
	BackendEndpoint string `mapstructure:"backend-endpoint"`
	LogLevel        string `mapstructure:"log-level"`
	ConfigFile      string `mapstructure:"config"`
	DataDir         string `mapstructure:"data-dir"`

	RingBufferSize   int           `mapstructure:"ring-buffer-size"`
	WorkerCount      int           `mapstructure:"worker-count"`
	ShardCount       int           `mapstructure:"shard-count"`
	GlobalBudget     int           `mapstructure:"global-budget"`
	PerAttrCap       int           `mapstructure:"per-attr-cap"`
	TTLStale         time.Duration `mapstructure:"ttl-stale"`
	TTLPurge         time.Duration `mapstructure:"ttl-purge"`
	PersistInterval  time.Duration `mapstructure:"persist-interval"`
	PersistBatchSize int           `mapstructure:"persist-batch-size"`
	ShutdownTimeout  time.Duration `mapstructure:"shutdown-timeout"`

	DriftInterval   time.Duration `mapstructure:"drift-interval"`
	DriftBufferSize int           `mapstructure:"drift-buffer-size"`

	SuggestHighCardThreshold int64   `mapstructure:"suggest-high-card-threshold"`
	SuggestHighCardUtil      float64 `mapstructure:"suggest-high-card-util"`

	// CollapseTracking enables the observe-only live FD/collapse candidate
	// tracker (ISI-8570) on the extraction hot path. Off by default: it adds a
	// bounded re-parse per sampled task and holds HLL sketches in memory
	// (≈ CollapseMaxPairs × 3 × 2^14 B — ~24 MB at the 512 default).
	CollapseTracking          bool  `mapstructure:"collapse-tracking"`
	CollapseSampleEvery       int   `mapstructure:"collapse-sample-every"`
	CollapseHighCardThreshold int64 `mapstructure:"collapse-high-card-threshold"`
	CollapseMaxScopes         int   `mapstructure:"collapse-max-scopes"`
	CollapseMaxPairs          int   `mapstructure:"collapse-max-pairs"`

	BackendInsecure bool `mapstructure:"backend-insecure"`

	Enforcement EnforcementConfig `mapstructure:"enforcement"`

	Assist AssistConfig `mapstructure:"assist"`
}

// AssistConfig is the opt-in WS2-ML LLM-assisted pipeline-draft feature
// (ISI-8517). Enabled defaults to false — the endpoint returns 503 until an
// operator turns it on and points it at a bring-your-own LLM. The API key is
// never stored in config (it would leak into logs/ConfigMaps); APIKeyEnv names
// the environment variable the key is read from at startup. The feature is
// control-plane only (POST /api/v1/builder/assist), so spend is bounded and
// user-triggered.
type AssistConfig struct {
	Enabled         bool          `mapstructure:"enabled"`
	Endpoint        string        `mapstructure:"endpoint"`          // BYO OpenAI-compatible chat/completions URL
	Model           string        `mapstructure:"model"`             // model name sent to the endpoint
	APIKeyEnv       string        `mapstructure:"api-key-env"`       // env var holding the endpoint API key (never the key itself)
	Timeout         time.Duration `mapstructure:"timeout"`           // per-request LLM-call deadline
	MaxContextAttrs int           `mapstructure:"max-context-attrs"` // cap on observed attributes (metadata only) in a prompt
	MaxSteps        int           `mapstructure:"max-steps"`         // cap on transforms a single draft may contribute
	MaxTokens       int           `mapstructure:"max-tokens"`        // cap on model completion tokens (0 = server default)
}

// EnforcementConfig is the opt-in active-enforcement stage (WS0 design,
// docs/architecture/enforcement-stage.md). Enabled defaults to false so the
// proxy stays byte-for-byte transparent for observation-only users.
type EnforcementConfig struct {
	Enabled       bool                           `mapstructure:"enabled"`
	Mode          string                         `mapstructure:"mode"`           // observe | enforce
	FailOpen      bool                           `mapstructure:"fail-open"`      // default true
	Timeout       time.Duration                  `mapstructure:"timeout"`        // per-signal eval deadline (backstop)
	MaxBodyBytes  int                            `mapstructure:"max-body-bytes"` // 0 = no limit
	Cardinality   CardinalityEnforcementConfig   `mapstructure:"cardinality"`
	SensitiveData SensitiveDataEnforcementConfig `mapstructure:"sensitive-data"`
}

// CardinalityEnforcementConfig configures the WS4a cardinality policy.
type CardinalityEnforcementConfig struct {
	Action        string           `mapstructure:"action"`         // drop | sample
	DefaultBudget int64            `mapstructure:"default-budget"` // 0 = only explicitly-budgeted attrs
	SampleRate    float64          `mapstructure:"sample-rate"`    // fraction of rogue values to keep (sample action)
	Budgets       map[string]int64 `mapstructure:"budgets"`        // per-attribute distinct-value budgets
}

// SensitiveDataEnforcementConfig configures the WS4b PII/secret/token policy.
// The built-in rule set (email, credit card, SSN, AWS key, PEM key, JWT, bearer)
// is always the starting point and every rule defaults to report (detect-only).
// Actions promotes a rule to redact or block; Disabled turns rules off. Opt-in
// per rule keeps false-positive blast radius small (ISI-8513).
type SensitiveDataEnforcementConfig struct {
	Enabled  bool              `mapstructure:"enabled"`  // register the policy at all
	Actions  map[string]string `mapstructure:"actions"`  // rule id -> report|redact|block
	Disabled []string          `mapstructure:"disabled"` // rule ids to disable
}

func Default() *Config {
	return &Config{
		OTLPHTTPPort:     4318,
		OTLPGRPCPort:     4317,
		APIPort:          8080,
		LogLevel:         "info",
		DataDir:          "./data",
		RingBufferSize:   10000,
		WorkerCount:      runtime.NumCPU(),
		ShardCount:       64,
		GlobalBudget:     10000,
		PerAttrCap:       1000,
		TTLStale:         24 * time.Hour,
		TTLPurge:         7 * 24 * time.Hour,
		PersistInterval:  100 * time.Millisecond,
		PersistBatchSize: 1000,
		ShutdownTimeout:  30 * time.Second,
		DriftInterval:    time.Minute,
		DriftBufferSize:  1000,

		SuggestHighCardThreshold: 1000,
		SuggestHighCardUtil:      0.8,

		CollapseTracking:          false,
		CollapseSampleEvery:       1,
		CollapseHighCardThreshold: 100,
		CollapseMaxScopes:         64,
		CollapseMaxPairs:          512, // ~24MB worst-case at p=14; safe for blind opt-in

		BackendInsecure: true,
		Enforcement: EnforcementConfig{
			Enabled:  false,
			Mode:     "observe",
			FailOpen: true,
			Timeout:  10 * time.Millisecond,
			Cardinality: CardinalityEnforcementConfig{
				Action: "drop",
			},
		},
		// #nosec G101 -- APIKeyEnv is the NAME of the env var the key is read from, not a credential. Storing a key here is exactly what this field exists to avoid.
		Assist: AssistConfig{
			Enabled:         false,
			APIKeyEnv:       "SEMCONV_PROXY_ASSIST_API_KEY",
			Timeout:         30 * time.Second,
			MaxContextAttrs: 200,
			MaxSteps:        50,
			MaxTokens:       1024,
		},
	}
}

func (c *Config) Validate() error {
	if c.BackendEndpoint == "" {
		return fmt.Errorf("config: backend-endpoint is required")
	}
	if c.OTLPHTTPPort <= 0 || c.OTLPHTTPPort > 65535 {
		return fmt.Errorf("config: otlp-http-port must be between 1 and 65535, got %d", c.OTLPHTTPPort)
	}
	if c.OTLPGRPCPort <= 0 || c.OTLPGRPCPort > 65535 {
		return fmt.Errorf("config: otlp-grpc-port must be between 1 and 65535, got %d", c.OTLPGRPCPort)
	}
	if c.APIPort <= 0 || c.APIPort > 65535 {
		return fmt.Errorf("config: api-port must be between 1 and 65535, got %d", c.APIPort)
	}
	if c.RingBufferSize <= 0 {
		return fmt.Errorf("config: ring-buffer-size must be positive, got %d", c.RingBufferSize)
	}
	if c.ShardCount <= 0 {
		return fmt.Errorf("config: shard-count must be positive, got %d", c.ShardCount)
	}
	if c.GlobalBudget <= 0 {
		return fmt.Errorf("config: global-budget must be positive, got %d", c.GlobalBudget)
	}
	if c.PerAttrCap <= 0 {
		return fmt.Errorf("config: per-attr-cap must be positive, got %d", c.PerAttrCap)
	}
	if err := c.Enforcement.validate(); err != nil {
		return err
	}
	if err := c.Assist.validate(); err != nil {
		return err
	}
	return nil
}

// validate checks the assist block only when it is enabled, so the disabled
// default never blocks startup. When enabled, an endpoint and model are required
// (there is nowhere to send the prompt otherwise) and the bounds must be sane.
func (a *AssistConfig) validate() error {
	if !a.Enabled {
		return nil
	}
	if strings.TrimSpace(a.Endpoint) == "" {
		return fmt.Errorf("config: assist.endpoint is required when assist.enabled is true")
	}
	if strings.TrimSpace(a.Model) == "" {
		return fmt.Errorf("config: assist.model is required when assist.enabled is true")
	}
	if a.Timeout < 0 {
		return fmt.Errorf("config: assist.timeout must not be negative, got %s", a.Timeout)
	}
	if a.MaxContextAttrs < 0 {
		return fmt.Errorf("config: assist.max-context-attrs must not be negative, got %d", a.MaxContextAttrs)
	}
	if a.MaxSteps < 0 {
		return fmt.Errorf("config: assist.max-steps must not be negative, got %d", a.MaxSteps)
	}
	return nil
}

// validate checks the enforcement block only when it is enabled, so a disabled
// stage (the default) never blocks startup regardless of its other fields.
func (e *EnforcementConfig) validate() error {
	if !e.Enabled {
		return nil
	}
	switch e.Mode {
	case "", "observe", "enforce":
	default:
		return fmt.Errorf("config: enforcement.mode must be observe or enforce, got %q", e.Mode)
	}
	if e.Timeout < 0 {
		return fmt.Errorf("config: enforcement.timeout must not be negative, got %s", e.Timeout)
	}
	switch e.Cardinality.Action {
	case "", "drop", "sample":
	default:
		return fmt.Errorf("config: enforcement.cardinality.action must be drop or sample, got %q", e.Cardinality.Action)
	}
	if r := e.Cardinality.SampleRate; r < 0 || r > 1 {
		return fmt.Errorf("config: enforcement.cardinality.sample-rate must be in [0,1], got %v", r)
	}
	for id, act := range e.SensitiveData.Actions {
		switch act {
		case "report", "redact", "block":
		default:
			return fmt.Errorf("config: enforcement.sensitive-data.actions[%q] must be report, redact, or block, got %q", id, act)
		}
	}
	return nil
}

func (c *Config) OTLPHTTPAddr() string {
	return fmt.Sprintf(":%d", c.OTLPHTTPPort)
}

func (c *Config) OTLPGRPCAddr() string {
	return fmt.Sprintf(":%d", c.OTLPGRPCPort)
}

func (c *Config) APIAddr() string {
	return fmt.Sprintf(":%d", c.APIPort)
}

func (c *Config) Environ() map[string]string {
	return map[string]string{
		"SEMCONV_PROXY_BACKEND_ENDPOINT": c.BackendEndpoint,
		"SEMCONV_PROXY_OTLP_HTTP_PORT":   fmt.Sprintf("%d", c.OTLPHTTPPort),
		"SEMCONV_PROXY_OTLP_GRPC_PORT":   fmt.Sprintf("%d", c.OTLPGRPCPort),
		"SEMCONV_PROXY_API_PORT":         fmt.Sprintf("%d", c.APIPort),
		"SEMCONV_PROXY_LOG_LEVEL":        c.LogLevel,
		"SEMCONV_PROXY_DATA_DIR":         c.DataDir,
	}
}

// ApplyFile reads the YAML config file at path and overlays its values onto cfg.
// File keys may be snake_case (as emitted by the Helm ConfigMap, e.g. log_level)
// or hyphenated (matching the CLI flags, e.g. log-level); both are normalized to
// the struct's mapstructure tags before decoding. Keys absent from the file keep
// their existing value, so default-supplied fields are preserved. It is the
// lowest-priority overlay above defaults; callers apply ApplyEnv and ApplyFlags
// afterwards so env and explicit flags win, per docs/getting-started/configuration.md.
func ApplyFile(cfg *Config, path string) error {
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		return err
	}
	for _, key := range v.AllKeys() {
		if norm := strings.ReplaceAll(key, "_", "-"); norm != key {
			v.Set(norm, v.Get(key))
		}
	}
	return v.Unmarshal(cfg)
}

// envKeys maps the SEMCONV_PROXY_* environment variables to the Config
// mapstructure keys they override. Only the connection/runtime knobs that the
// Helm chart and 12-factor deployments expose as env are wired here, matching
// the table in docs/getting-started/configuration.md.
var envKeys = map[string]string{
	"SEMCONV_PROXY_BACKEND_ENDPOINT": "backend-endpoint",
	"SEMCONV_PROXY_OTLP_HTTP_PORT":   "otlp-http-port",
	"SEMCONV_PROXY_OTLP_GRPC_PORT":   "otlp-grpc-port",
	"SEMCONV_PROXY_API_PORT":         "api-port",
	"SEMCONV_PROXY_LOG_LEVEL":        "log-level",
	"SEMCONV_PROXY_DATA_DIR":         "data-dir",

	"SEMCONV_PROXY_ENFORCEMENT_ENABLED":                    "enforcement.enabled",
	"SEMCONV_PROXY_ENFORCEMENT_MODE":                       "enforcement.mode",
	"SEMCONV_PROXY_ENFORCEMENT_FAIL_OPEN":                  "enforcement.fail-open",
	"SEMCONV_PROXY_ENFORCEMENT_TIMEOUT":                    "enforcement.timeout",
	"SEMCONV_PROXY_ENFORCEMENT_MAX_BODY_BYTES":             "enforcement.max-body-bytes",
	"SEMCONV_PROXY_ENFORCEMENT_SENSITIVE_DATA_ENABLED":     "enforcement.sensitive-data.enabled",
	"SEMCONV_PROXY_ENFORCEMENT_CARDINALITY_ACTION":         "enforcement.cardinality.action",
	"SEMCONV_PROXY_ENFORCEMENT_CARDINALITY_DEFAULT_BUDGET": "enforcement.cardinality.default-budget",
	"SEMCONV_PROXY_ENFORCEMENT_CARDINALITY_SAMPLE_RATE":    "enforcement.cardinality.sample-rate",

	"SEMCONV_PROXY_ASSIST_ENABLED":     "assist.enabled",
	"SEMCONV_PROXY_ASSIST_ENDPOINT":    "assist.endpoint",
	"SEMCONV_PROXY_ASSIST_MODEL":       "assist.model",
	"SEMCONV_PROXY_ASSIST_API_KEY_ENV": "assist.api-key-env",
}

// ApplyEnv overlays any set SEMCONV_PROXY_* environment variables onto cfg.
// Unset variables are skipped so they never clobber a config-file or default
// value. Env takes precedence over the config file but is overridden by
// explicit CLI flags (see ApplyFlags).
func ApplyEnv(cfg *Config) error {
	v := viper.New()
	set := false
	for env, key := range envKeys {
		if val, ok := os.LookupEnv(env); ok {
			v.Set(key, val)
			set = true
		}
	}
	if !set {
		return nil
	}
	return v.Unmarshal(cfg)
}

// ApplyFlags overlays explicitly-set CLI flags onto cfg, the highest-priority
// source. Flags left at their default are not visited and so never clobber a
// value supplied by the config file or environment.
func ApplyFlags(cfg *Config, flags *pflag.FlagSet) error {
	v := viper.New()
	set := false
	flags.Visit(func(f *pflag.Flag) {
		v.Set(f.Name, f.Value.String())
		set = true
	})
	if !set {
		return nil
	}
	return v.Unmarshal(cfg)
}

func EnsureDataDir(path string) error {
	if path == "" {
		path = "./data"
	}
	return os.MkdirAll(path, 0755)
}
