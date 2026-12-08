package mockprincipal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"bimasakti-payment-adapter/internal/crypto"
	"bimasakti-payment-adapter/internal/domain"
)

// BehaviorMode controls how Mock Principal responds to a newly seen payment reference.
type BehaviorMode string

const (
	ModeDirect             BehaviorMode = "DIRECT"
	ModeTimeoutAfterRecord BehaviorMode = "TIMEOUT_AFTER_RECORD"
	ModeHoldResponse       BehaviorMode = "HOLD_RESPONSE"
)

// BehaviorConfig configures Mock Principal's deterministic response behavior.
type BehaviorConfig struct {
	Mode                  BehaviorMode
	DirectStatus          domain.TransactionStatus
	TimeoutDelay          time.Duration
	TimeoutRecordedStatus domain.TransactionStatus
	RecordedCh            chan string
	ReleaseCh             <-chan struct{}
}

// PaymentRecord represents a payment processed and stored by Mock Principal.
type PaymentRecord struct {
	Reference string                   `json:"reference"`
	BillID    string                   `json:"billId"`
	Amount    int64                    `json:"amount"`
	Status    domain.TransactionStatus `json:"status"`
	CreatedAt time.Time                `json:"createdAt"`
}

// Stats exposes inspectable telemetry for tests and local debugging.
type Stats struct {
	ProcessedCount   int                      `json:"processedCount"`
	RequestsReceived int                      `json:"requestsReceived"`
	Records          map[string]PaymentRecord `json:"records"`
}

// CallbackPayload is the JSON webhook contract sent from Mock Principal to Adapter.
type CallbackPayload struct {
	EventID   string                   `json:"eventId"`
	Reference string                   `json:"reference"`
	Status    domain.TransactionStatus `json:"status"`
	Amount    int64                    `json:"amount"`
}

// Service implements a thread-safe HTTP Mock Principal with reference-level
// idempotency, conflict rejection, fault injection, and signed callback delivery.
type Service struct {
	mu                 sync.Mutex
	hmacSecret         string
	defaultCallbackURL string
	httpClient         *http.Client

	behavior         BehaviorConfig
	records          map[string]PaymentRecord
	processedCount   int
	requestsReceived int
}

// New creates a Mock Principal service configured with DIRECT PENDING responses by default.
func New(hmacSecret, defaultCallbackURL string) *Service {
	return &Service{
		hmacSecret:         hmacSecret,
		defaultCallbackURL: strings.TrimSpace(defaultCallbackURL),
		httpClient:         &http.Client{Timeout: 5 * time.Second},
		behavior: BehaviorConfig{
			Mode:                  ModeDirect,
			DirectStatus:          domain.StatusPending,
			TimeoutDelay:          3 * time.Second,
			TimeoutRecordedStatus: domain.StatusSuccess,
		},
		records: make(map[string]PaymentRecord),
	}
}

// SetBehavior updates the Mock Principal response mode safely.
func (s *Service) SetBehavior(cfg BehaviorConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cfg.Mode == "" {
		cfg.Mode = ModeDirect
	}
	if cfg.DirectStatus == "" {
		cfg.DirectStatus = domain.StatusPending
	}
	if cfg.TimeoutDelay <= 0 {
		cfg.TimeoutDelay = 3 * time.Second
	}
	if cfg.TimeoutRecordedStatus == "" {
		cfg.TimeoutRecordedStatus = domain.StatusSuccess
	}
	s.behavior = cfg
}

// Reset clears all stored payment records and counters.
func (s *Service) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.records = make(map[string]PaymentRecord)
	s.processedCount = 0
	s.requestsReceived = 0
}

// ProcessedCount returns the number of unique payments processed by Mock Principal.
func (s *Service) ProcessedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.processedCount
}

// RequestsReceived returns the total number of HTTP payment requests received.
func (s *Service) RequestsReceived() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestsReceived
}

// Record retrieves a copy of a stored PaymentRecord by reference.
func (s *Service) Record(reference string) (PaymentRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[reference]
	return rec, ok
}

// Stats returns a thread-safe snapshot of Mock Principal telemetry.
func (s *Service) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	recordsCopy := make(map[string]PaymentRecord, len(s.records))
	for k, v := range s.records {
		recordsCopy[k] = v
	}
	return Stats{
		ProcessedCount:   s.processedCount,
		RequestsReceived: s.requestsReceived,
		Records:          recordsCopy,
	}
}

// SendCallback marshals payload to raw JSON, signs it with HMAC-SHA256 in X-Signature,
// and POSTs it to callbackURL (or defaultCallbackURL if empty).
func (s *Service) SendCallback(ctx context.Context, callbackURL string, payload CallbackPayload) (int, []byte, error) {
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal callback payload: %w", err)
	}
	sig := crypto.SignHex(rawBody, s.hmacSecret)
	return s.SendCallbackRaw(ctx, callbackURL, rawBody, sig)
}

// SendCallbackRaw sends rawBody to callbackURL with an explicit X-Signature header value.
func (s *Service) SendCallbackRaw(ctx context.Context, callbackURL string, rawBody []byte, signature string) (int, []byte, error) {
	targetURL := strings.TrimSpace(callbackURL)
	if targetURL == "" {
		targetURL = s.defaultCallbackURL
	}
	if targetURL == "" {
		return 0, nil, fmt.Errorf("callbackURL is required")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		return 0, nil, fmt.Errorf("create callback request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-Signature", signature)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("send callback request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read callback response: %w", err)
	}
	return resp.StatusCode, respBody, nil
}

