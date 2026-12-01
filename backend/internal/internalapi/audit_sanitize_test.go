package internalapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
)

func TestSanitizeMetadataStrictCoverage(t *testing.T) {
	// 1. Nil metadata defaults to empty JSON object {}, never null
	nilSafe, err := internalapi.SanitizeMetadataStrict(nil)
	if err != nil {
		t.Fatalf("SanitizeMetadataStrict(nil): %v", err)
	}
	rawNil, err := json.Marshal(nilSafe)
	if err != nil || string(rawNil) != "{}" {
		t.Fatalf("expected {}, got %s (err=%v)", string(rawNil), err)
	}

	// 2. Empty metadata persists as {}
	emptySafe, err := internalapi.SanitizeMetadataStrict(map[string]any{})
	if err != nil {
		t.Fatalf("SanitizeMetadataStrict(empty): %v", err)
	}
	rawEmpty, _ := json.Marshal(emptySafe)
	if string(rawEmpty) != "{}" {
		t.Fatalf("expected {}, got %s", string(rawEmpty))
	}

	// 3. Nested maps, typed maps/slices, mixed-case/hyphen/underscore sensitive keys,
	//    pin, jwt, cookie, csrf, bearer, and inline secrets
	in := map[string]any{
		"safe_count":     42,
		"PIN":            "1234",
		"user-jwt":       "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature12345",
		"Session Cookie": "sid=abc",
		"X-CSRF-Token":   "csrf-secret",
		"Bearer_Header":  "Bearer topsecret",
		"nested": map[string]any{
			"safe_note": "Fee balance checked",
			"auth_pin":  "9999",
			"csrf":      "abc",
			"inline":    "Authorization Bearer supersecrettoken123 and pin=4321",
		},
		"typed_map": map[string]string{
			"ok":     "visible",
			"cookie": "drop-me",
			"jwt":    "drop-me",
		},
		"typed_slice": []string{
			"safe-entry",
			"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature12345",
		},
		"items": []any{
			map[string]any{
				"student_id": "stu-1",
				"bearer":     "secret-bearer",
				"csrf_token": "secret-csrf",
			},
		},
	}

	cleaned, err := internalapi.SanitizeMetadataStrict(in)
	if err != nil {
		t.Fatalf("SanitizeMetadataStrict: %v", err)
	}
	encodedBytes, err := json.Marshal(cleaned)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	encoded := string(encodedBytes)

	for _, forbidden := range []string{
		"1234", "9999", "4321",
		"eyJhbGciOiJIUzI1NiJ9",
		"sid=abc", "csrf-secret", "topsecret",
		"supersecrettoken123", "drop-me", "secret-bearer", "secret-csrf",
	} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("sanitized metadata leaked %q: %s", forbidden, encoded)
		}
	}
	for _, kept := range []string{"safe_count", "42", "Fee balance checked", "visible", "safe-entry", "stu-1"} {
		if !strings.Contains(encoded, kept) {
			t.Fatalf("sanitized metadata dropped safe value %q: %s", kept, encoded)
		}
	}

	// 4. Unsupported metadata types must be rejected clearly
	type unsupportedStruct struct{ Secret string }
	_, err = internalapi.SanitizeMetadataStrict(map[string]any{
		"bad": unsupportedStruct{Secret: "must-not-pass"},
	})
	var apiErr *contracts.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for unsupported metadata type, got %v", err)
	}
}
