package codex

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Error categories, mirroring the Python client.
const (
	CategoryConnection = "connection"
	CategoryAuth       = "auth"
	CategoryTimeout    = "timeout"
	CategoryProtocol   = "protocol"
	CategoryServer     = "server"
	CategoryUnknown    = "unknown"
)

var errorHints = map[string]string{
	CategoryConnection: "Check the codex binary exists and runs (`codex --version`); " +
		"set CODEX_BIN to its path if it is not on PATH.",
	CategoryAuth: "Codex is not authenticated for this provider. Re-run its login/setup " +
		"flow, then retry; do not paste tokens into prompts or logs.",
	CategoryTimeout: "The turn/request did not finish in time. Retry with a larger " +
		"timeout, or resume the same thread to continue where it left off.",
	CategoryProtocol: "Client and app-server disagree on the protocol. Upgrade codex-cli " +
		"and this client together; check `codex app-server generate-ts`.",
	CategoryServer: "The app-server/provider returned an error. Retry once; if it persists, " +
		"check provider status and the raw error detail.",
	CategoryUnknown: "Retry once; if it persists, capture the raw error detail and stderr tail.",
}

// Error is a categorised app-server error with a next-step hint.
type CodexError struct {
	Method   string
	Raw      any // raw error value from the server (or a string)
	Category string
	Hint     string
}

func NewError(method string, raw any) *CodexError {
	cat := ClassifyError(raw)
	return &CodexError{Method: method, Raw: raw, Category: cat, Hint: errorHints[cat]}
}

func NewCategorisedError(method string, raw any, category string) *CodexError {
	return &CodexError{Method: method, Raw: raw, Category: category, Hint: errorHints[category]}
}

func (e *CodexError) Error() string {
	return fmt.Sprintf("[%s] %s: %s", e.Category, e.Method, ErrorMessage(e.Raw))
}

// Friendly renders category + message + next step; verbose adds the raw detail.
func (e *CodexError) Friendly(verbose bool) string {
	lines := []string{
		fmt.Sprintf("error (%s): %s", e.Category, ErrorMessage(e.Raw)),
		"next step: " + e.Hint,
	}
	if verbose {
		raw, _ := json.Marshal(e.Raw)
		if len(raw) > 2000 {
			raw = raw[:2000]
		}
		lines = append(lines, fmt.Sprintf("raw: method=%s error=%s", e.Method, raw))
	}
	return strings.Join(lines, "\n")
}

// TimeoutError is a *CodexError with category "timeout"; test with IsTimeout.
type TimeoutError struct{ *CodexError }

func NewTimeoutError(method string, raw any) *TimeoutError {
	return &TimeoutError{NewCategorisedError(method, raw, CategoryTimeout)}
}

func IsTimeout(err error) bool {
	_, ok := err.(*TimeoutError)
	return ok
}

// ClassifyError buckets an error value: connection | auth | timeout |
// protocol | server | unknown.
func ClassifyError(raw any) string {
	var text string
	if s, ok := raw.(string); ok {
		text = strings.ToLower(s)
	} else {
		b, _ := json.Marshal(raw)
		text = strings.ToLower(string(b))
	}
	contains := func(keys ...string) bool {
		for _, k := range keys {
			if strings.Contains(text, k) {
				return true
			}
		}
		return false
	}
	switch {
	case contains("timed out", "timeout", "deadline"):
		return CategoryTimeout
	case contains("401", "403", "unauthorized", "unauthenticated",
		"invalid api key", "authentication", "login required"):
		return CategoryAuth
	case contains("app-server exited", "connection refused", "broken pipe",
		"no such file", "not found: codex", "eof"):
		return CategoryConnection
	case contains("method not found", "-32601", "-32602", "invalid params",
		"unknown variant", "missing field", "deserialize"):
		return CategoryProtocol
	}
	if m, ok := raw.(map[string]any); ok {
		if _, has := m["code"]; has {
			return CategoryServer
		}
	}
	if contains("500", "502", "503", "429", "rate limit", "overloaded") {
		return CategoryServer
	}
	return CategoryUnknown
}

// ErrorMessage extracts a human message from a raw error value.
func ErrorMessage(raw any) string {
	if m, ok := raw.(map[string]any); ok {
		for _, key := range []string{"message", "error"} {
			if v, ok := m[key].(string); ok && v != "" {
				return v
			}
		}
		b, _ := json.Marshal(raw)
		if len(b) > 300 {
			b = b[:300]
		}
		return string(b)
	}
	return fmt.Sprintf("%v", raw)
}
