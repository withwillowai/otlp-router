// Package config loads the router's static configuration and defines the
// target list the UI edits at runtime.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/withwillowai/otlp-router/internal/filter"
)

// Config is read once at startup. Everything here is owned by the operator
// (Helm values, a mounted file or OTLP_ROUTER_* variables); the UI cannot
// change it.
type Config struct {
	Listen    Listen `yaml:"listen"`
	PublicURL string `yaml:"publicUrl"`
	Auth      Auth   `yaml:"auth"`
	ReadOnly  bool   `yaml:"readOnly"`
	Store     Store  `yaml:"store"`
	// Peers is host:port of a DNS name that resolves to every replica's admin
	// listener, e.g. a headless Service. When set, the UI's stats add up all
	// replicas instead of showing only the one that served the request.
	Peers string `yaml:"peers"`
	// DisableLive hides the UI's live view of recent requests and stops
	// keeping them in memory.
	DisableLive bool `yaml:"disableLive"`
	// LiveContent also keeps the telemetry of the latest requests in memory
	// and shows it on the Live page, as received and as each target got it.
	// Off by default because it can contain prompts. Ignored when DisableLive.
	LiveContent bool     `yaml:"liveContent"`
	Targets     []Target `yaml:"targets"`
}

type Listen struct {
	OTLPGRPC string `yaml:"otlpGrpc"`
	OTLPHTTP string `yaml:"otlpHttp"`
	Admin    string `yaml:"admin"`
}

type Auth struct {
	Admin AdminUser `yaml:"admin"`
	// SessionSecret signs UI session cookies. Must be shared by all replicas.
	SessionSecret string `yaml:"sessionSecret"`
	// IngestTokens are accepted as "Authorization: Bearer <token>" on OTLP
	// ingest, alongside the tokens created in the UI.
	IngestTokens []string `yaml:"ingestTokens"`
	// AllowUnauthenticatedIngest accepts telemetry without any token. Without
	// it, ingest is rejected until a token exists.
	AllowUnauthenticatedIngest bool `yaml:"allowUnauthenticatedIngest"`
}

type AdminUser struct {
	Username string `yaml:"username"`
	// Exactly one of Password or PasswordHash (bcrypt) must be set.
	Password     string `yaml:"password"`
	PasswordHash string `yaml:"passwordHash"`
}

type StoreType string

const (
	StoreMemory    StoreType = "memory"
	StoreFile      StoreType = "file"
	StoreConfigMap StoreType = "configmap"
)

type Store struct {
	Type      StoreType `yaml:"type"`
	Path      string    `yaml:"path"`
	ConfigMap struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"configMap"`
}

type TargetType string

const (
	TypeOTLPHTTP TargetType = "otlphttp"
	TypeOTLPGRPC TargetType = "otlpgrpc"
	TypeWillow   TargetType = "willow"
)

// Target is one destination. Values in Headers, Willow.Token and filter salts
// may be ${env:NAME} references, resolved when the exporter is built, so
// secrets never have to be stored in the target list itself.
type Target struct {
	ID       string     `yaml:"id" json:"id"`
	Name     string     `yaml:"name" json:"name"`
	Enabled  bool       `yaml:"enabled" json:"enabled"`
	Type     TargetType `yaml:"type" json:"type"`
	Endpoint string     `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	// Encoding is proto or json, for otlphttp. Willow always uses json.
	Encoding    string            `yaml:"encoding,omitempty" json:"encoding,omitempty"`
	Compression string            `yaml:"compression,omitempty" json:"compression,omitempty"`
	Insecure    bool              `yaml:"insecure,omitempty" json:"insecure,omitempty"`
	Headers     map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// PassthroughHeaders are copied from the inbound request, e.g. x-device-id.
	PassthroughHeaders []string        `yaml:"passthroughHeaders,omitempty" json:"passthroughHeaders,omitempty"`
	Signals            Signals         `yaml:"signals" json:"signals"`
	Agents             []string        `yaml:"agents,omitempty" json:"agents,omitempty"`
	Filters            []filter.Rule   `yaml:"filters,omitempty" json:"filters,omitempty"`
	Willow             *WillowSettings `yaml:"willow,omitempty" json:"willow,omitempty"`
}

type Signals struct {
	Traces  bool `yaml:"traces" json:"traces"`
	Metrics bool `yaml:"metrics" json:"metrics"`
	Logs    bool `yaml:"logs" json:"logs"`
}

func (s Signals) Has(signal string) bool {
	switch signal {
	case "traces":
		return s.Traces
	case "metrics":
		return s.Metrics
	case "logs":
		return s.Logs
	}
	return false
}

type WillowSettings struct {
	// Org is the org slug, used to build the hosted URL. Not needed for custom.
	Org string `yaml:"org,omitempty" json:"org,omitempty"`
	// Token is the org's OTLP token ("<org>:<signature>").
	Token string `yaml:"token" json:"token"`
	// Region is where the org lives: us (default), eu, custom for an
	// on-prem or custom-domain Willow reached at ConnectURL, or gateway for
	// an internal Willow gateway reached at GatewayURL.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// ConnectURL is the org's Willow connect URL, e.g.
	// https://willow.acme.internal. Required when Region is custom.
	ConnectURL string `yaml:"connectUrl,omitempty" json:"connectUrl,omitempty"`
	// GatewayURL is the internal Willow gateway, e.g.
	// http://willow-gateway.willow.svc:3000. Required when Region is gateway.
	GatewayURL string `yaml:"gatewayUrl,omitempty" json:"gatewayUrl,omitempty"`
	// BaseURL overrides the OTLP base URL entirely, including the /otlp path.
	BaseURL string `yaml:"baseUrl,omitempty" json:"baseUrl,omitempty"`
}

const (
	WillowRegionUS      = "us"
	WillowRegionEU      = "eu"
	WillowRegionCustom  = "custom"
	WillowRegionGateway = "gateway"
)

var willowApex = map[string]string{
	WillowRegionUS: "withwillow.ai",
	WillowRegionEU: "eu.withwillow.ai",
}

// WillowDefaultPassthrough are the headers Willow uses to attribute telemetry.
var WillowDefaultPassthrough = []string{"x-device-id", "x-user-email", "x-willow-platform"}

func Load(path string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		dec.KnownFields(true)
		if err := dec.Decode(cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	// Only operator-owned fields are expanded here. Target references stay
	// unexpanded so they are persisted as references, not secrets.
	cfg.PublicURL = ExpandEnv(cfg.PublicURL)
	cfg.Auth.Admin.Username = ExpandEnv(cfg.Auth.Admin.Username)
	cfg.Auth.Admin.Password = ExpandEnv(cfg.Auth.Admin.Password)
	cfg.Auth.Admin.PasswordHash = ExpandEnv(cfg.Auth.Admin.PasswordHash)
	cfg.Auth.SessionSecret = ExpandEnv(cfg.Auth.SessionSecret)
	cfg.Peers = ExpandEnv(cfg.Peers)
	var tokens []string
	for _, t := range cfg.Auth.IngestTokens {
		tokens = append(tokens, strings.Split(ExpandEnv(t), ",")...)
	}
	cfg.Auth.IngestTokens = tokens
	if err := cfg.applyEnv(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	return cfg, cfg.validate()
}

// Willow filters for a target seeded from the environment, matching the Helm
// chart's willow.filters default.
var willowEnvFilters = []filter.Rule{
	{Type: filter.DropLogEvents, Names: []string{"*user_prompt", "*.user_prompt", "gen_ai.user.message"}},
	{Type: filter.Redact, Builtins: true},
}

// applyEnv fills what the config file leaves empty from OTLP_ROUTER_*
// variables, so `docker run -e ...` works without a config file. A value in
// the file always wins.
func (c *Config) applyEnv() error {
	setFromEnv(&c.PublicURL, "OTLP_ROUTER_PUBLIC_URL")
	setFromEnv(&c.Auth.Admin.Username, "OTLP_ROUTER_ADMIN_USERNAME")
	if c.Auth.Admin.Password == "" && c.Auth.Admin.PasswordHash == "" {
		setFromEnv(&c.Auth.Admin.PasswordHash, "OTLP_ROUTER_ADMIN_PASSWORD_HASH")
		if c.Auth.Admin.PasswordHash == "" {
			setFromEnv(&c.Auth.Admin.Password, "OTLP_ROUTER_ADMIN_PASSWORD")
		}
	}
	setFromEnv(&c.Auth.SessionSecret, "OTLP_ROUTER_SESSION_SECRET")
	if strings.TrimSpace(strings.Join(c.Auth.IngestTokens, "")) == "" {
		c.Auth.IngestTokens = strings.Split(os.Getenv("OTLP_ROUTER_INGEST_TOKENS"), ",")
	}
	if c.Store.Type == "" {
		c.Store.Type = StoreType(os.Getenv("OTLP_ROUTER_STORE"))
	}
	setFromEnv(&c.Store.Path, "OTLP_ROUTER_STORE_PATH")
	setFromEnv(&c.Peers, "OTLP_ROUTER_PEERS")
	if v := os.Getenv("OTLP_ROUTER_DISABLE_LIVE"); v != "" && !c.DisableLive {
		disable, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("OTLP_ROUTER_DISABLE_LIVE must be true or false: %w", err)
		}
		c.DisableLive = disable
	}
	if v := os.Getenv("OTLP_ROUTER_LIVE_CONTENT"); v != "" && !c.LiveContent {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("OTLP_ROUTER_LIVE_CONTENT must be true or false: %w", err)
		}
		c.LiveContent = on
	}

	org := strings.TrimSpace(os.Getenv("OTLP_ROUTER_WILLOW_ORG"))
	connectURL := strings.TrimSpace(os.Getenv("OTLP_ROUTER_WILLOW_CONNECT_URL"))
	gatewayURL := strings.TrimSpace(os.Getenv("OTLP_ROUTER_WILLOW_GATEWAY_URL"))
	if len(c.Targets) > 0 || (org == "" && connectURL == "" && gatewayURL == "") {
		return nil
	}
	if os.Getenv("WILLOW_OTLP_TOKEN") == "" {
		return fmt.Errorf("WILLOW_OTLP_TOKEN is required with OTLP_ROUTER_WILLOW_ORG, OTLP_ROUTER_WILLOW_CONNECT_URL or OTLP_ROUTER_WILLOW_GATEWAY_URL")
	}
	region := os.Getenv("OTLP_ROUTER_WILLOW_REGION")
	if region == "" && org == "" {
		region = WillowRegionCustom
		if connectURL == "" {
			region = WillowRegionGateway
		}
	}
	c.Targets = []Target{{
		Name:    "Willow",
		Type:    TypeWillow,
		Enabled: true,
		Willow: &WillowSettings{
			Org:        org,
			Region:     region,
			ConnectURL: connectURL,
			GatewayURL: gatewayURL,
			// A reference, so the store keeps the variable name, not the token.
			Token: "${env:WILLOW_OTLP_TOKEN}",
		},
		Filters: slices.Clone(willowEnvFilters),
	}}
	return nil
}

func setFromEnv(field *string, name string) {
	if *field == "" {
		*field = os.Getenv(name)
	}
}

func (c *Config) applyDefaults() {
	if c.Listen.OTLPGRPC == "" {
		c.Listen.OTLPGRPC = ":4317"
	}
	if c.Listen.OTLPHTTP == "" {
		c.Listen.OTLPHTTP = ":4318"
	}
	if c.Listen.Admin == "" {
		c.Listen.Admin = ":8080"
	}
	if c.Auth.Admin.Username == "" {
		c.Auth.Admin.Username = "admin"
	}
	if c.Store.Type == "" {
		c.Store.Type = StoreMemory
	}
	var tokens []string
	for _, t := range c.Auth.IngestTokens {
		if t = strings.TrimSpace(t); t != "" {
			tokens = append(tokens, t)
		}
	}
	c.Auth.IngestTokens = tokens
}

func (c *Config) validate() error {
	if c.Auth.Admin.Password == "" && c.Auth.Admin.PasswordHash == "" {
		return fmt.Errorf("an admin password is required: set OTLP_ROUTER_ADMIN_PASSWORD, or auth.admin.password or auth.admin.passwordHash in the config file")
	}
	switch c.Store.Type {
	case StoreMemory:
	case StoreFile:
		if c.Store.Path == "" {
			return fmt.Errorf("store.path is required for the file store")
		}
	case StoreConfigMap:
		if c.Store.ConfigMap.Name == "" {
			return fmt.Errorf("store.configMap.name is required for the configmap store")
		}
	default:
		return fmt.Errorf("unknown store.type %q", c.Store.Type)
	}
	if c.Peers != "" {
		if _, _, err := net.SplitHostPort(c.Peers); err != nil {
			return fmt.Errorf("peers must be host:port, e.g. otlp-router-peers:8080: %w", err)
		}
		// Replicas prove to each other that they are peers with it.
		if c.Auth.SessionSecret == "" {
			return fmt.Errorf("auth.sessionSecret is required with peers")
		}
	}
	_, err := NormalizeTargets(c.Targets)
	return err
}

var envRef = regexp.MustCompile(`\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandEnv replaces ${env:NAME} with the environment variable's value.
func ExpandEnv(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(m string) string {
		return os.Getenv(envRef.FindStringSubmatch(m)[1])
	})
}

// IsEnvRef reports whether s is only an ${env:NAME} reference.
func IsEnvRef(s string) bool {
	loc := envRef.FindStringIndex(s)
	return loc != nil && loc[0] == 0 && loc[1] == len(s)
}

var idClean = regexp.MustCompile(`[^a-z0-9-]+`)

// NormalizeTargets fills defaults and validates the list. It returns a copy.
func NormalizeTargets(in []Target) ([]Target, error) {
	out := make([]Target, 0, len(in))
	seen := map[string]bool{}
	for i, t := range in {
		t.Name = strings.TrimSpace(t.Name)
		if t.Name == "" {
			return nil, fmt.Errorf("target %d: name is required", i+1)
		}
		if t.ID == "" {
			t.ID = strings.Trim(idClean.ReplaceAllString(strings.ToLower(t.Name), "-"), "-")
		}
		if seen[t.ID] {
			return nil, fmt.Errorf("target %q: duplicate id %q", t.Name, t.ID)
		}
		seen[t.ID] = true
		if t.Signals == (Signals{}) {
			t.Signals = Signals{Traces: true, Metrics: true, Logs: true}
		}
		switch t.Type {
		case TypeOTLPHTTP:
			if t.Encoding == "" {
				t.Encoding = "proto"
			}
			if t.Encoding != "proto" && t.Encoding != "json" {
				return nil, fmt.Errorf("target %q: encoding must be proto or json", t.Name)
			}
		case TypeOTLPGRPC:
		case TypeWillow:
			if t.Willow == nil || t.Willow.Token == "" {
				return nil, fmt.Errorf("target %q: willow.token is required", t.Name)
			}
			w := *t.Willow
			w.Org = strings.TrimSpace(w.Org)
			w.Region = strings.ToLower(strings.TrimSpace(w.Region))
			if w.Region == "" {
				w.Region = WillowRegionUS
			}
			switch _, hosted := willowApex[w.Region]; {
			case hosted:
				w.ConnectURL = ""
				w.GatewayURL = ""
				if w.Org == "" && w.BaseURL == "" {
					return nil, fmt.Errorf("target %q: willow.org is required", t.Name)
				}
			case w.Region == WillowRegionCustom:
				u, err := normalizeConnectURL(w.ConnectURL)
				if err != nil {
					return nil, fmt.Errorf("target %q: willow.connectUrl: %w", t.Name, err)
				}
				w.ConnectURL = u
				w.GatewayURL = ""
			case w.Region == WillowRegionGateway:
				u, err := normalizeBaseURL(w.GatewayURL, "the gateway region", "http://willow-gateway.willow.svc:3000")
				if err != nil {
					return nil, fmt.Errorf("target %q: willow.gatewayUrl: %w", t.Name, err)
				}
				w.GatewayURL = u
				w.ConnectURL = ""
			default:
				return nil, fmt.Errorf("target %q: willow.region must be us, eu, custom or gateway", t.Name)
			}
			t.Willow = &w
			t.Encoding = "json"
			t.Endpoint = ""
			if t.PassthroughHeaders == nil {
				t.PassthroughHeaders = WillowDefaultPassthrough
			}
		default:
			return nil, fmt.Errorf("target %q: type must be otlphttp, otlpgrpc or willow", t.Name)
		}
		if t.Type != TypeWillow && t.Endpoint == "" {
			return nil, fmt.Errorf("target %q: endpoint is required", t.Name)
		}
		if t.Compression != "" && t.Compression != "gzip" && t.Compression != "none" {
			return nil, fmt.Errorf("target %q: compression must be gzip or none", t.Name)
		}
		if _, err := filter.Compile(t.Filters); err != nil {
			return nil, fmt.Errorf("target %q: %w", t.Name, err)
		}
		out = append(out, t)
	}
	return out, nil
}

var otlpSuffix = regexp.MustCompile(`(/otlp(/v1(/(traces|metrics|logs))?)?)?/*$`)

// normalizeConnectURL accepts the connect URL as an admin would copy it,
// with or without a trailing /otlp or signal path.
func normalizeConnectURL(raw string) (string, error) {
	return normalizeBaseURL(raw, "the custom region", "https://willow.acme.internal")
}

// normalizeBaseURL validates an http(s) base URL and strips a trailing /otlp
// or signal path. what and example only shape the error messages.
func normalizeBaseURL(raw, what, example string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("required for %s, e.g. %s", what, example)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("must be an http(s) URL such as %s", example)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("must not include credentials, a query or a fragment")
	}
	u.Path = otlpSuffix.ReplaceAllString(u.Path, "")
	u.RawPath = ""
	return u.String(), nil
}

// ResolvedEndpoint is where the exporter sends, derived for Willow targets.
func (t Target) ResolvedEndpoint() string {
	if t.Type == TypeWillow && t.Willow != nil {
		return WillowEndpoint(t.Willow)
	}
	return t.Endpoint
}

func WillowEndpoint(w *WillowSettings) string {
	if w.BaseURL != "" {
		return strings.TrimRight(w.BaseURL, "/")
	}
	if w.Region == WillowRegionCustom {
		return w.ConnectURL + "/otlp"
	}
	if w.Region == WillowRegionGateway {
		return w.GatewayURL + "/otlp"
	}
	apex, ok := willowApex[w.Region]
	if !ok {
		apex = willowApex[WillowRegionUS]
	}
	return fmt.Sprintf("https://%s.%s/otlp", w.Org, apex)
}
