package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime configuration for both the Adapter and Mock Principal services.
type Config struct {
	AdapterPort       string
	MockPrincipalPort string
	PrincipalBaseURL  string
	PrincipalTimeout  time.Duration
	CallbackBaseURL   string
	HMACSecret        string
	DBPath            string
}

// Load reads configuration from environment variables with sensible local defaults.
func Load() Config {
	timeoutMS := getEnvInt("PRINCIPAL_TIMEOUT_MS", 2000)
	if timeoutMS <= 0 {
		timeoutMS = 2000
	}

	return Config{
		AdapterPort:       getEnv("ADAPTER_PORT", "8080"),
		MockPrincipalPort: getEnv("MOCK_PRINCIPAL_PORT", "8081"),
		PrincipalBaseURL:  strings.TrimRight(getEnv("PRINCIPAL_BASE_URL", "http://localhost:8081"), "/"),
		PrincipalTimeout:  time.Duration(timeoutMS) * time.Millisecond,
		CallbackBaseURL:   strings.TrimRight(getEnv("CALLBACK_BASE_URL", "http://localhost:8080"), "/"),
		HMACSecret:        getEnv("HMAC_SECRET", "bimasakti-test-secret"),
		DBPath:            getEnv("DB_PATH", "adapter.db"),
	}
}

func getEnv(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return fallback
	}
	return parsed
}

