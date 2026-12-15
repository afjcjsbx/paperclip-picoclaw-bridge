// Package config loads runtime configuration for the Paperclip <-> PicoClaw bridge.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// SessionStrategy controls how an A2A contextId (and therefore a PicoClaw
// conversation) is selected for a Paperclip wake.
type SessionStrategy string

const (
	// SessionIssue keeps one PicoClaw conversation per Paperclip issue. This is
	// the default and mirrors the OpenClaw gateway adapter's "issue" strategy.
	SessionIssue SessionStrategy = "issue"
	// SessionFixed uses a single configured conversation for every wake.
	SessionFixed SessionStrategy = "fixed"
	// SessionRun starts a fresh conversation for every Paperclip run.
	SessionRun SessionStrategy = "run"
)

// Config is the bridge runtime configuration.
type Config struct {
	// Addr is the listen address of the bridge HTTP server (default ":8080").
	Addr string
	// AuthToken, when set, must be presented by Paperclip on incoming requests
	// via "Authorization: Bearer <token>" or "X-Bridge-Token: <token>".
	AuthToken string
	// MCPToken, when set, must be presented by PicoClaw as
	// "Authorization: Bearer <token>" on the /mcp/paperclip endpoint. When
	// empty the endpoint falls back to AuthToken.
	MCPToken string
	// PaperclipAPIURL is the Paperclip base URL handed to PicoClaw (no /api suffix).
	PaperclipAPIURL string
	// PaperclipAPIKey is the default Paperclip agent API key handed to PicoClaw.
	// Per-agent requests can override it with the X-Paperclip-Api-Key header.
	PaperclipAPIKey string
	// PicoclawA2AURL is the base URL of PicoClaw's inbound A2A channel
	// (for example http://picoclaw:9900 or http://picoclaw:9900/a2a).
	PicoclawA2AURL string
	// PicoclawA2AToken is the bearer token for PicoClaw's A2A channel.
	PicoclawA2AToken string
	// SessionStrategy selects the A2A contextId strategy.
	SessionStrategy SessionStrategy
	// SessionKey is the fixed context key used when SessionStrategy is "fixed".
	SessionKey string
	// MaxWait bounds one wake end-to-end. Zero disables the bridge-level bound
	// and relies on the incoming request context and PicoClaw's task timeout.
	MaxWait time.Duration
}

// Default values used when the corresponding environment variable is unset.
const (
	DefaultAddr            = ":8080"
	DefaultPicoclawA2AURL  = "http://picoclaw:9900"
	DefaultPaperclipAPIURL = "http://paperclip:3100"
	DefaultSessionKey      = "paperclip"
	DefaultMaxWait         = 15 * time.Minute
)

// Load reads configuration from getenv (normally os.Getenv).
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, errors.New("config: nil getenv")
	}
	get := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}

	cfg := Config{
		Addr:             get("BRIDGE_ADDR", DefaultAddr),
		AuthToken:        strings.TrimSpace(getenv("BRIDGE_AUTH_TOKEN")),
		MCPToken:         strings.TrimSpace(getenv("BRIDGE_MCP_TOKEN")),
		PaperclipAPIURL:  get("PAPERCLIP_API_URL", DefaultPaperclipAPIURL),
		PaperclipAPIKey:  strings.TrimSpace(getenv("PAPERCLIP_API_KEY")),
		PicoclawA2AURL:   get("PICOCLAW_A2A_URL", DefaultPicoclawA2AURL),
		PicoclawA2AToken: strings.TrimSpace(getenv("PICOCLAW_A2A_TOKEN")),
		SessionKey:       get("BRIDGE_SESSION_KEY", DefaultSessionKey),
	}

	strategy := SessionStrategy(strings.ToLower(get("BRIDGE_SESSION_STRATEGY", string(SessionIssue))))
	switch strategy {
	case SessionIssue, SessionFixed, SessionRun:
		cfg.SessionStrategy = strategy
	default:
		return Config{}, fmt.Errorf("config: invalid BRIDGE_SESSION_STRATEGY %q (want issue, fixed or run)", strategy)
	}

	if raw := strings.TrimSpace(getenv("BRIDGE_MAX_WAIT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid BRIDGE_MAX_WAIT %q: %w", raw, err)
		}
		if d < 0 {
			return Config{}, fmt.Errorf("config: BRIDGE_MAX_WAIT must not be negative")
		}
		cfg.MaxWait = d
	} else {
		cfg.MaxWait = DefaultMaxWait
	}

	cfg.PaperclipAPIURL = strings.TrimRight(cfg.PaperclipAPIURL, "/")
	cfg.PicoclawA2AURL = strings.TrimRight(cfg.PicoclawA2AURL, "/")

	if err := validateHTTPURL("PAPERCLIP_API_URL", cfg.PaperclipAPIURL); err != nil {
		return Config{}, err
	}
	if err := validateHTTPURL("PICOCLAW_A2A_URL", cfg.PicoclawA2AURL); err != nil {
		return Config{}, err
	}
	if cfg.Addr == "" {
		return Config{}, errors.New("config: BRIDGE_ADDR must not be empty")
	}
	return cfg, nil
}

func validateHTTPURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("config: invalid %s %q: %w", name, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("config: %s must be an http(s) URL, got %q", name, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("config: %s must include a host, got %q", name, raw)
	}
	return nil
}
