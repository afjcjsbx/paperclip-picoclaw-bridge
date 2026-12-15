package config

import (
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(envMap(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Addr != DefaultAddr {
		t.Errorf("Addr = %q", cfg.Addr)
	}
	if cfg.PicoclawA2AURL != DefaultPicoclawA2AURL {
		t.Errorf("PicoclawA2AURL = %q", cfg.PicoclawA2AURL)
	}
	if cfg.PaperclipAPIURL != DefaultPaperclipAPIURL {
		t.Errorf("PaperclipAPIURL = %q", cfg.PaperclipAPIURL)
	}
	if cfg.SessionStrategy != SessionIssue {
		t.Errorf("SessionStrategy = %q", cfg.SessionStrategy)
	}
	if cfg.MaxWait != DefaultMaxWait {
		t.Errorf("MaxWait = %v", cfg.MaxWait)
	}
}

func TestLoadOverridesAndTrimsSlash(t *testing.T) {
	cfg, err := Load(envMap(map[string]string{
		"BRIDGE_ADDR":             "0.0.0.0:9000",
		"BRIDGE_AUTH_TOKEN":       " bridge-secret ",
		"BRIDGE_MCP_TOKEN":        " mcp-secret ",
		"BRIDGE_SESSION_STRATEGY": "FIXED",
		"BRIDGE_SESSION_KEY":      "team",
		"BRIDGE_MAX_WAIT":         "2m",
		"PICOCLAW_A2A_URL":        "http://picoclaw:9900/",
		"PICOCLAW_A2A_TOKEN":      "pc-token",
		"PAPERCLIP_API_URL":       "http://paperclip:3100/",
		"PAPERCLIP_API_KEY":       "agent-key",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Addr != "0.0.0.0:9000" || cfg.AuthToken != "bridge-secret" || cfg.MCPToken != "mcp-secret" {
		t.Errorf("unexpected addr/token: %+v", cfg)
	}
	if cfg.SessionStrategy != SessionFixed || cfg.SessionKey != "team" {
		t.Errorf("unexpected session config: %+v", cfg)
	}
	if cfg.MaxWait != 2*time.Minute {
		t.Errorf("MaxWait = %v", cfg.MaxWait)
	}
	if cfg.PicoclawA2AURL != "http://picoclaw:9900" || cfg.PaperclipAPIURL != "http://paperclip:3100" {
		t.Errorf("URLs not trimmed: %+v", cfg)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"bad strategy", map[string]string{"BRIDGE_SESSION_STRATEGY": "weird"}},
		{"bad max wait", map[string]string{"BRIDGE_MAX_WAIT": "soon"}},
		{"negative max wait", map[string]string{"BRIDGE_MAX_WAIT": "-1s"}},
		{"bad paperclip url", map[string]string{"PAPERCLIP_API_URL": "ftp://x"}},
		{"missing host", map[string]string{"PICOCLAW_A2A_URL": "http://"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(envMap(tc.env)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
