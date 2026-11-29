package billing_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
)

func testPasskeyBase64Key(seed byte) string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func TestPasskeyCipherRoundTripAndFailures(t *testing.T) {
	keyA := testPasskeyBase64Key(1)
	keyB := testPasskeyBase64Key(99)

	cipherA, err := billing.NewPasskeyCipher(keyA)
	if err != nil {
		t.Fatalf("NewPasskeyCipher valid key: %v", err)
	}
	cipherB, err := billing.NewPasskeyCipher(keyB)
	if err != nil {
		t.Fatalf("NewPasskeyCipher keyB: %v", err)
	}

	secret := "bfb279f9aa9bdbcf158e97dd71a467cd2e0c893059b10f78e6b72ada1ed2c919"
	ct1, err := cipherA.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #1: %v", err)
	}
	ct2, err := cipherA.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("expected random nonces to produce distinct ciphertexts")
	}
	if strings.Contains(ct1, secret) {
		t.Fatal("ciphertext must never contain plaintext passkey")
	}

	got, err := cipherA.Decrypt(ct1)
	if err != nil {
		t.Fatalf("Decrypt valid ciphertext: %v", err)
	}
	if got != secret {
		t.Fatalf("decrypted passkey mismatch: got %q, want %q", got, secret)
	}

	// Wrong key, plaintext, and tampered ciphertext must all fail without leaking secrets.
	badInputs := []struct {
		name   string
		cipher *billing.PasskeyCipher
		input  string
	}{
		{"wrong key", cipherB, ct1},
		{"unencrypted plaintext", cipherA, secret},
		{"tampered ciphertext", cipherA, ct1[:len(ct1)-2] + "AA"},
		{"invalid base64", cipherA, "v1:!!!not-base64!!!"},
		{"empty ciphertext", cipherA, ""},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			plain, err := tc.cipher.Decrypt(tc.input)
			if err == nil || plain != "" {
				t.Fatalf("expected decrypt failure, got plain=%q err=%v", plain, err)
			}
			if strings.Contains(err.Error(), secret) || (tc.input != "" && strings.Contains(err.Error(), tc.input)) {
				t.Fatalf("error leaked secret or ciphertext: %v", err)
			}
		})
	}

	// Invalid key lengths and malformed base64 rejected without echoing key.
	for _, badKey := range []string{"", "not-base64!", base64.StdEncoding.EncodeToString([]byte("short-key"))} {
		if _, err := billing.NewPasskeyCipher(badKey); !errors.Is(err, billing.ErrInvalidPasskeyKey) {
			t.Fatalf("expected ErrInvalidPasskeyKey for %q, got %v", badKey, err)
		}
	}
}

func TestHTTPDarajaClientDecryptsPerSchoolPasskeyAndFailsClosedWithoutDecryptor(t *testing.T) {
	cipherA, err := billing.NewPasskeyCipher(testPasskeyBase64Key(7))
	if err != nil {
		t.Fatal(err)
	}

	school1Passkey := "school-1-live-passkey"
	school2Passkey := "school-2-live-passkey"
	school1Encrypted, err := cipherA.Encrypt(school1Passkey)
	if err != nil {
		t.Fatal(err)
	}
	school2Encrypted, err := cipherA.Encrypt(school2Passkey)
	if err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 2, 10, 22, 0, 0, 0, time.UTC) // EAT 20260211010000
	expectedTS := billing.DarajaTimestamp(fixedNow)

	var seenPasswords []string
	var seenShortcodes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v1/generate":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_123"}`))
		case "/mpesa/stkpushquery/v1/query":
			var body struct {
				BusinessShortCode string `json:"BusinessShortCode"`
				Password          string `json:"Password"`
				Timestamp         string `json:"Timestamp"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode query payload: %v", err)
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			seenShortcodes = append(seenShortcodes, body.BusinessShortCode)
			seenPasswords = append(seenPasswords, body.Password)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MerchantRequestID":"m1","CheckoutRequestID":"c1","ResultCode":"0","ResultDesc":"ok","MpesaReceiptNumber":"RCPT001"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 1. Missing DecryptPasskey must fail closed and NEVER send ciphertext to Daraja.
	clientWithoutDecryptor := &billing.HTTPDarajaClient{
		BaseURL:        server.URL,
		ConsumerKey:    "ck",
		ConsumerSecret: "cs",
		HTTPClient:     server.Client(),
		Now:            func() time.Time { return fixedNow },
	}
	_, err = clientWithoutDecryptor.QuerySTKStatus(context.Background(), billing.DarajaSTKQueryRequest{
		Config: billing.DarajaSchoolConfig{
			SchoolID:    "11111111-1111-4111-8111-111111111111",
			Shortcode:   "600111",
			Environment: "sandbox",
			Passkey:     school1Encrypted,
		},
		CheckoutRequestID: "c1",
	})
	var apiErr *contracts.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "MPESA_NOT_CONFIGURED" {
		t.Fatalf("expected MPESA_NOT_CONFIGURED when DecryptPasskey is nil, got %v", err)
	}
	if len(seenPasswords) != 0 {
		t.Fatalf("expected 0 Daraja query requests without decryptor, got %d", len(seenPasswords))
	}

	// 2. Decryption failure must fail safely without sending ciphertext.
	wrongCipher, _ := billing.NewPasskeyCipher(testPasskeyBase64Key(42))
	clientWrongKey := &billing.HTTPDarajaClient{
		BaseURL:        server.URL,
		ConsumerKey:    "ck",
		ConsumerSecret: "cs",
		DecryptPasskey: wrongCipher.Decrypt,
		HTTPClient:     server.Client(),
		Now:            func() time.Time { return fixedNow },
	}
	_, err = clientWrongKey.QuerySTKStatus(context.Background(), billing.DarajaSTKQueryRequest{
		Config: billing.DarajaSchoolConfig{
			SchoolID:    "11111111-1111-4111-8111-111111111111",
			Shortcode:   "600111",
			Environment: "sandbox",
			Passkey:     school1Encrypted,
		},
		CheckoutRequestID: "c1",
	})
	if !errors.As(err, &apiErr) || apiErr.Code != "MPESA_NOT_CONFIGURED" {
		t.Fatalf("expected MPESA_NOT_CONFIGURED on decrypt failure, got %v", err)
	}
	if strings.Contains(err.Error(), school1Passkey) || strings.Contains(err.Error(), school1Encrypted) {
		t.Fatalf("error message leaked passkey material: %v", err)
	}
	if len(seenPasswords) != 0 {
		t.Fatalf("expected 0 Daraja query requests on decrypt failure, got %d", len(seenPasswords))
	}

	// 3. Valid decryptor uses each school's own decrypted passkey and shortcode.
	clientValid := &billing.HTTPDarajaClient{
		BaseURL:        server.URL,
		ConsumerKey:    "ck",
		ConsumerSecret: "cs",
		DecryptPasskey: cipherA.Decrypt,
		HTTPClient:     server.Client(),
		Now:            func() time.Time { return fixedNow },
	}
	for _, tc := range []struct {
		shortcode string
		encrypted string
		plaintext string
	}{
		{"600111", school1Encrypted, school1Passkey},
		{"600222", school2Encrypted, school2Passkey},
	} {
		resp, err := clientValid.QuerySTKStatus(context.Background(), billing.DarajaSTKQueryRequest{
			Config: billing.DarajaSchoolConfig{
				SchoolID:    "11111111-1111-4111-8111-111111111111",
				Shortcode:   tc.shortcode,
				Environment: "sandbox",
				Passkey:     tc.encrypted,
			},
			CheckoutRequestID: "c1",
		})
		if err != nil {
			t.Fatalf("QuerySTKStatus for shortcode %s: %v", tc.shortcode, err)
		}
		if resp.ReceiptNumber != "RCPT001" {
			t.Fatalf("unexpected receipt %q", resp.ReceiptNumber)
		}
	}

	want1 := base64.StdEncoding.EncodeToString([]byte("600111" + school1Passkey + expectedTS))
	want2 := base64.StdEncoding.EncodeToString([]byte("600222" + school2Passkey + expectedTS))
	if len(seenPasswords) != 2 || seenPasswords[0] != want1 || seenPasswords[1] != want2 {
		t.Fatalf("unexpected Daraja query passwords: got %v, want [%s %s]", seenPasswords, want1, want2)
	}
	if seenShortcodes[0] != "600111" || seenShortcodes[1] != "600222" {
		t.Fatalf("unexpected shortcodes: %v", seenShortcodes)
	}
}
