package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SignHex computes the HMAC-SHA256 digest of rawBody using secret and encodes it
// as a lowercase hexadecimal string suitable for the X-Signature header.
func SignHex(rawBody []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyHex validates signatureHex against the HMAC-SHA256 digest of rawBody
// using constant-time comparison (hmac.Equal).
func VerifyHex(rawBody []byte, secret, signatureHex string) bool {
	if secret == "" {
		return false
	}
	trimmed := strings.TrimSpace(signatureHex)
	if trimmed == "" {
		return false
	}

	providedMAC, err := hex.DecodeString(trimmed)
	if err != nil || len(providedMAC) != sha256.Size {
		return false
	}

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	expectedMAC := mac.Sum(nil)

	return hmac.Equal(providedMAC, expectedMAC)
}

