package logging

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog"
)

// Do not try to find every possible secret in upstream errors. MAX, Synapse,
// Chromium and the Matrix SDK all embed arbitrary remote data in free text.
// Emit only locally defined diagnostics and validated operational metadata.
var sourceLine = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.go:[0-9]{1,6}$`)

func diagnostic(source, msg string) string {
	s := strings.ToLower(msg)
	switch {
	case strings.Contains(s, "connection refused"):
		return "connection refused"
	case strings.Contains(s, "no such host"):
		return "DNS lookup failed"
	case strings.Contains(s, "deadline exceeded") || strings.Contains(s, "timeout"):
		return "operation timed out"
	case strings.Contains(s, "context canceled"):
		return "operation cancelled"
	case strings.Contains(s, "permission denied"):
		return "permission denied"
	case strings.Contains(s, "no space left"):
		return "storage full"
	case strings.Contains(s, "certificate"):
		return "TLS certificate error"
	case strings.Contains(s, "m_unknown_token"):
		return "Matrix session rejected"
	case strings.Contains(s, "m_forbidden"):
		return "Matrix access denied"
	case strings.Contains(s, "m_limit_exceeded"):
		return "Matrix rate limit"
	case strings.Contains(s, "m_not_found"):
		return "Matrix resource missing"
	case strings.Contains(s, "auth.token-invalid"):
		return "MAX session rejected"
	case strings.Contains(s, "another instance"):
		return "bridge already running"
	case strings.Contains(s, "failed to load config") || strings.Contains(s, "unmarshal"):
		return "invalid configuration or input"
	case strings.Contains(s, "failed to generate registration"):
		return "registration failed"
	case strings.Contains(s, "failed to initialize bridge"):
		return "bridge initialization failed"
	case strings.Contains(s, "failed to decrypt"):
		return "decryption failed"
	case strings.Contains(s, "failed to encrypt"):
		return "encryption failed"
	case strings.Contains(s, "failed to save"):
		return "storage write failed"
	case strings.Contains(s, "failed to send"):
		return "send failed"
	case strings.Contains(s, "failed to fetch"):
		return "fetch failed"
	case strings.Contains(s, "failed to upload"):
		return "upload failed"
	case strings.Contains(s, "failed to download"):
		return "download failed"
	case strings.Contains(s, "invalid signature"):
		return "invalid signature"
	case strings.Contains(s, "panic"):
		return "panic"
	}
	switch {
	case strings.HasPrefix(s, "[catchup]"):
		return "history check"
	case strings.HasPrefix(s, "[outbox]"):
		return "outgoing queue"
	case strings.HasPrefix(s, "[max ws"):
		return "MAX connection"
	case strings.HasPrefix(s, "[max auth"):
		return "MAX authentication"
	case strings.HasPrefix(s, "[go chromedp"):
		return "browser login"
	case strings.Contains(source, "crypto") || strings.HasPrefix(s, "[e2ee"):
		return "encryption"
	case strings.Contains(source, "database") || strings.HasPrefix(source, "db_"):
		return "database"
	case strings.Contains(source, "media"):
		return "media transfer"
	case strings.Contains(s, "http request"):
		return "Matrix HTTP request"
	case strings.Contains(s, "starting mautrix-max"):
		return "bridge starting"
	default:
		return "bridge event"
	}
}

func safeEvent(out zerolog.Logger, level zerolog.Level, source string) *zerolog.Event {
	e := out.WithLevel(level)
	if name := filepath.Base(source); sourceLine.MatchString(name) {
		e.Str("source", name)
	}
	return e
}

// SDK events can include secrets in the error, message, URL, nested fields,
// and even field names. Rebuild a fresh event instead of forwarding the JSON.
type sdkWriter struct{ out zerolog.Logger }

func (w sdkWriter) Write(p []byte) (int, error) { return w.WriteLevel(zerolog.InfoLevel, p) }
func (w sdkWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	var entry struct {
		Caller    string `json:"caller"`
		Component string `json:"component"`
		Message   string `json:"message"`
		Error     string `json:"error"`
		Status    int    `json:"status_code"`
	}
	if json.Unmarshal(p, &entry) != nil {
		w.out.WithLevel(level).Msg("unrecognized SDK event")
		return len(p), nil
	}
	e := safeEvent(w.out, level, entry.Caller)
	if entry.Component == "crypto" {
		e.Str("component", "crypto")
	}
	if entry.Status >= 100 && entry.Status <= 599 {
		e.Int("status_code", entry.Status)
	}
	e.Msg(diagnostic(entry.Caller, entry.Message+" "+entry.Error))
	return len(p), nil
}
