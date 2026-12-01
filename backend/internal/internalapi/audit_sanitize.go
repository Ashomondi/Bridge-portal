package internalapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
)

const (
	// Aligned strictly with migration 000004 ai_action_logs column definitions:
	// feature VARCHAR(50) NOT NULL, intent VARCHAR(50), action_taken VARCHAR(100).
	maxAIAuditFeatureLen  = 50
	maxAIAuditIntentLen   = 50
	maxAIAuditActionLen   = 100
	maxAIAuditEndpointLen = 300
	maxAIAuditEndpoints   = 50
	maxAuditMetadataDepth = 16
)

// secretValuePattern matches inline secrets in free-form audit strings:
// Bearer tokens, JWTs (eyJ...\.eyJ...\....), and key=value / key:value pairs
// for sensitive identifiers.
var (
	bearerSecretRe = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]+`)
	jwtTokenRe     = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	kvSecretRe     = regexp.MustCompile(`(?i)\b(pin|jwt|cookie|cookies|csrf|xsrf|bearer|token|tokens|secret|secrets|password|passwords|otp|passkey|apikey|api_key|auth|authorization|signature|credential|credentials|cvv|delegated|x-internal-service-token|x-user-context|x-delegated-session)\s*[:=]\s*[^\s,;]+`)
)

func isSensitiveKey(k string) bool {
	lower := strings.ToLower(strings.TrimSpace(k))
	clean := strings.ReplaceAll(strings.ReplaceAll(lower, "-", "_"), " ", "_")
	if strings.Contains(clean, "x_internal") ||
		strings.Contains(clean, "x_user_context") ||
		strings.Contains(clean, "x_delegated") ||
		strings.Contains(clean, "xsrf") ||
		strings.Contains(clean, "csrf") {
		return true
	}
	for _, part := range strings.Split(clean, "_") {
		switch part {
		case "key", "keys", "apikey", "privkey", "pubkey",
			"token", "tokens", "secret", "secrets",
			"password", "passwords", "passwd", "pwd",
			"otp", "passkey", "passkeys",
			"auth", "authorization", "bearer",
			"cookie", "cookies", "jwt", "csrf", "xsrf",
			"signature", "signatures", "credential", "credentials",
			"pin", "pins", "cvv", "delegated":
			return true
		}
	}
	return false
}

func scrubInlineSecrets(s string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	cleaned = bearerSecretRe.ReplaceAllString(cleaned, "Bearer [REDACTED]")
	cleaned = jwtTokenRe.ReplaceAllString(cleaned, "[REDACTED_JWT]")
	cleaned = kvSecretRe.ReplaceAllString(cleaned, "$1=[REDACTED]")
	return strings.TrimSpace(cleaned)
}

// sanitizeAuditField validates and sanitizes a short audit text field
// (feature, intent, action_taken). It strips query/fragment strings, scrubs
// inline secrets, and rejects values exceeding maxLen rather than silently
// truncating into a DB constraint error.
func sanitizeAuditField(fieldName, value string, maxLen int, required bool) (string, error) {
	trimmed := strings.TrimSpace(value)
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	cleaned := scrubInlineSecrets(trimmed)
	if required && cleaned == "" {
		return "", contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", fmt.Sprintf("%s is required.", fieldName))
	}
	if len(cleaned) > maxLen {
		return "", contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", fmt.Sprintf("%s must be at most %d characters.", fieldName, maxLen))
	}
	return cleaned, nil
}

// sanitizeAuditEndpoints sanitizes endpoint paths/URLs by stripping query
// parameters, fragments, userinfo, and inline secrets, deduplicating entries,
// and bounding length and count.
func sanitizeAuditEndpoints(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		cleaned := strings.TrimSpace(raw)
		if cleaned == "" {
			continue
		}
		if idx := strings.IndexAny(cleaned, "?#"); idx >= 0 {
			cleaned = cleaned[:idx]
		}
		lower := strings.ToLower(cleaned)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			if parsed, err := url.Parse(cleaned); err == nil && parsed.Host != "" {
				parsed.User = nil
				parsed.RawQuery = ""
				parsed.Fragment = ""
				cleaned = parsed.String()
			} else {
				continue
			}
		} else if !strings.HasPrefix(cleaned, "/") {
			continue
		}
		cleaned = scrubInlineSecrets(cleaned)
		if cleaned == "" || len(cleaned) > maxAIAuditEndpointLen {
			continue
		}
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		out = append(out, cleaned)
		if len(out) >= maxAIAuditEndpoints {
			break
		}
	}
	return out
}

// SanitizeMetadataStrict recursively sanitizes audit metadata, defaulting nil
// maps to an empty non-nil JSON object ({}) and rejecting unsupported Go types
// where deep sanitization cannot be guaranteed.
//
// Supported types: nil, bool, string, integer/float numeric primitives,
// json.Number, map[string]any, map[string]string, []any, []string,
// []map[string]any.
func SanitizeMetadataStrict(in map[string]any) (map[string]any, error) {
	if in == nil {
		return map[string]any{}, nil
	}
	return sanitizeMapStrict(in, 0)
}

func sanitizeMapStrict(in map[string]any, depth int) (map[string]any, error) {
	if depth > maxAuditMetadataDepth {
		return nil, contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", "metadata nesting depth exceeds allowed limit.")
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveKey(k) {
			continue
		}
		cleaned, err := sanitizeValueStrict(v, depth+1)
		if err != nil {
			return nil, err
		}
		out[k] = cleaned
	}
	return out, nil
}

func sanitizeValueStrict(val any, depth int) (any, error) {
	if depth > maxAuditMetadataDepth {
		return nil, contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", "metadata nesting depth exceeds allowed limit.")
	}
	switch v := val.(type) {
	case nil, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, json.Number:
		return v, nil
	case string:
		return scrubInlineSecrets(v), nil
	case map[string]any:
		if v == nil {
			return map[string]any{}, nil
		}
		return sanitizeMapStrict(v, depth)
	case map[string]string:
		out := make(map[string]any, len(v))
		for k, sv := range v {
			if isSensitiveKey(k) {
				continue
			}
			out[k] = scrubInlineSecrets(sv)
		}
		return out, nil
	case []any:
		cleaned := make([]any, 0, len(v))
		for _, item := range v {
			c, err := sanitizeValueStrict(item, depth+1)
			if err != nil {
				return nil, err
			}
			cleaned = append(cleaned, c)
		}
		return cleaned, nil
	case []string:
		cleaned := make([]any, 0, len(v))
		for _, item := range v {
			cleaned = append(cleaned, scrubInlineSecrets(item))
		}
		return cleaned, nil
	case []map[string]any:
		cleaned := make([]any, 0, len(v))
		for _, item := range v {
			if item == nil {
				cleaned = append(cleaned, map[string]any{})
				continue
			}
			c, err := sanitizeMapStrict(item, depth+1)
			if err != nil {
				return nil, err
			}
			cleaned = append(cleaned, c)
		}
		return cleaned, nil
	default:
		return nil, contracts.Fail(http.StatusUnprocessableEntity, "INVALID_AI_AUDIT_LOG", fmt.Sprintf("metadata contains unsupported value type %T.", val))
	}
}

// SanitizeMetadata strips sensitive keys (passwords, tokens, keys, OTPs, pins,
// JWTs, cookies, CSRF tokens, bearer values, signatures, credentials)
// recursively and always returns a non-nil JSON object map.
func SanitizeMetadata(in map[string]any) map[string]any {
	cleaned, err := SanitizeMetadataStrict(in)
	if err != nil {
		return map[string]any{}
	}
	return cleaned
}
