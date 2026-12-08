package config_test

import (
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/config"
)

func TestLoad_DefaultsAndOverrides(t *testing.T) {
	t.Setenv("ADAPTER_PORT", "")
	t.Setenv("MOCK_PRINCIPAL_PORT", "")
	t.Setenv("PRINCIPAL_BASE_URL", "")
	t.Setenv("PRINCIPAL_TIMEOUT_MS", "")
	t.Setenv("CALLBACK_BASE_URL", "")
	t.Setenv("HMAC_SECRET", "")
	t.Setenv("DB_PATH", "")

	def := config.Load()
	if def.AdapterPort != "8080" || def.MockPrincipalPort != "8081" {
		t.Fatalf("unexpected default ports: %+v", def)
	}
	if def.PrincipalTimeout != 2000*time.Millisecond {
		t.Fatalf("expected 2000ms timeout, got %v", def.PrincipalTimeout)
	}

	t.Setenv("ADAPTER_PORT", "9090")
	t.Setenv("PRINCIPAL_BASE_URL", "http://127.0.0.1:9091/")
	t.Setenv("PRINCIPAL_TIMEOUT_MS", "350")
	t.Setenv("HMAC_SECRET", "custom-secret")

	custom := config.Load()
	if custom.AdapterPort != "9090" {
		t.Fatalf("expected port 9090, got %q", custom.AdapterPort)
	}
	if custom.PrincipalBaseURL != "http://127.0.0.1:9091" {
		t.Fatalf("expected trailing slash trimmed, got %q", custom.PrincipalBaseURL)
	}
	if custom.PrincipalTimeout != 350*time.Millisecond {
		t.Fatalf("expected 350ms timeout, got %v", custom.PrincipalTimeout)
	}
	if custom.HMACSecret != "custom-secret" {
		t.Fatalf("expected custom-secret, got %q", custom.HMACSecret)
	}
}

