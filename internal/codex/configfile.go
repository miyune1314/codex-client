package codex

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// CodexConfig is the subset of ~/.codex/config.toml mcodex reports in
// task status: which model/effort a task actually ran with when the
// caller did not pass --model/--effort, and which provider endpoint
// served it. Credentials are never read into this struct.
type CodexConfig struct {
	Model    string // top-level `model`
	Effort   string // top-level `model_reasoning_effort`
	Provider string // top-level `model_provider`
	BaseURL  string // [model_providers.<Provider>] base_url, credentials stripped
}

// CodexHome is $CODEX_HOME, else ~/.codex.
func CodexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".codex"
	}
	return filepath.Join(home, ".codex")
}

// ReadCodexConfig parses config.toml with a deliberately tiny TOML
// subset reader (top-level string keys + one provider section). Any
// failure yields the zero value: status reporting must never break a task.
func ReadCodexConfig() CodexConfig {
	b, err := os.ReadFile(filepath.Join(CodexHome(), "config.toml"))
	if err != nil {
		return CodexConfig{}
	}
	return ParseCodexConfig(string(b))
}

// ParseCodexConfig is ReadCodexConfig over in-memory text (for tests).
func ParseCodexConfig(text string) CodexConfig {
	var cfg CodexConfig
	providerURLs := map[string]string{}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = tomlString(val)
		if val == "" {
			continue
		}
		switch {
		case section == "" && key == "model":
			cfg.Model = val
		case section == "" && key == "model_reasoning_effort":
			cfg.Effort = val
		case section == "" && key == "model_provider":
			cfg.Provider = val
		case strings.HasPrefix(section, "model_providers.") && key == "base_url":
			providerURLs[strings.TrimPrefix(section, "model_providers.")] = val
		}
	}
	if cfg.Provider != "" {
		cfg.BaseURL = SanitiseBaseURL(providerURLs[cfg.Provider])
	}
	return cfg
}

// tomlString extracts a basic/literal TOML string value; anything else
// (numbers, booleans, tables, arrays) returns "".
func tomlString(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
		q := v[0]
		if end := strings.IndexByte(v[1:], q); end >= 0 {
			return v[1 : 1+end]
		}
	}
	return ""
}

// SanitiseBaseURL strips userinfo and query/fragment so a base_url can
// be shown in status output without leaking embedded credentials.
func SanitiseBaseURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
