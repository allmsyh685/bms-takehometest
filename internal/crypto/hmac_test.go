package crypto_test

import (
	"strings"
	"testing"

	"bimasakti-payment-adapter/internal/crypto"
)

func TestHMACSignAndVerify(t *testing.T) {
	secret := "bimasakti-test-secret"
	body := []byte(`{"eventId":"EVT-001","reference":"TRX-001","status":"FAILED","amount":60000}`)

	sig := crypto.SignHex(body, secret)
	if len(sig) != 64 {
		t.Fatalf("expected 64-char hex signature, got len=%d (%q)", len(sig), sig)
	}
	if sig != strings.ToLower(sig) {
		t.Fatalf("expected lowercase hex signature, got %q", sig)
	}

	if !crypto.VerifyHex(body, secret, sig) {
		t.Fatalf("expected valid signature to verify true")
	}

	if !crypto.VerifyHex(body, secret, strings.ToUpper(sig)) {
		t.Fatalf("expected uppercase hex of valid signature to verify true")
	}

	// Tampered body (even whitespace change) must fail.
	tampered := []byte(`{"eventId":"EVT-001","reference":"TRX-001","status":"FAILED","amount":60000} `)
	if crypto.VerifyHex(tampered, secret, sig) {
		t.Fatalf("expected tampered body to verify false")
	}

	// Wrong secret must fail.
	if crypto.VerifyHex(body, "wrong-secret", sig) {
		t.Fatalf("expected wrong secret to verify false")
	}

	// Empty secret must fail.
	if crypto.VerifyHex(body, "", sig) {
		t.Fatalf("expected empty secret to verify false")
	}

	// Empty, invalid hex, or truncated signatures must fail.
	for _, bad := range []string{"", "   ", "not-hex!", "deadbeef", sig[:62]} {
		if crypto.VerifyHex(body, secret, bad) {
			t.Fatalf("expected invalid signature %q to verify false", bad)
		}
	}
}

