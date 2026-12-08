package principalclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"bimasakti-payment-adapter/internal/domain"
)

var (
	ErrTimeout          = errors.New("principal request timed out or network error")
	ErrConflict         = errors.New("principal rejected reference with conflicting payload")
	ErrUnexpectedStatus = errors.New("principal returned unexpected HTTP status")
)

// PaymentRequest is the outbound HTTP JSON contract from Adapter to Mock Principal.
type PaymentRequest struct {
	Reference string `json:"reference"`
	BillID    string `json:"billId"`
	Amount    int64  `json:"amount"`
}

// PaymentResponse is the HTTP JSON response contract from Mock Principal.
type PaymentResponse struct {
	Reference string                   `json:"reference"`
	Status    domain.TransactionStatus `json:"status"`
	Amount    int64                    `json:"amount"`
	RawBody   string                   `json:"-"`
}

// Client calls Mock Principal over HTTP with strict client timeouts.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// New creates a Principal HTTP client targeting baseURL with the specified timeout.
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

// Pay sends POST /principal/payments to Mock Principal over HTTP.
func (c *Client) Pay(ctx context.Context, req PaymentRequest) (PaymentResponse, error) {
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return PaymentResponse{}, fmt.Errorf("marshal principal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/principal/payments", bytes.NewReader(bodyBytes))
	if err != nil {
		return PaymentResponse{}, fmt.Errorf("create principal HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if isTimeoutOrNetworkErr(err) {
			return PaymentResponse{}, fmt.Errorf("%w: %v", ErrTimeout, err)
		}
		return PaymentResponse{}, fmt.Errorf("%w: %v", ErrTimeout, err)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return PaymentResponse{}, fmt.Errorf("%w: read response body: %v", ErrTimeout, err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var parsed PaymentResponse
		if err := json.Unmarshal(rawBody, &parsed); err != nil {
			return PaymentResponse{}, fmt.Errorf("decode principal response: %w", err)
		}
		if !parsed.Status.IsValid() {
			return PaymentResponse{}, fmt.Errorf("%w: invalid principal status %q", ErrUnexpectedStatus, parsed.Status)
		}
		parsed.RawBody = string(rawBody)
		return parsed, nil
	case http.StatusConflict:
		return PaymentResponse{}, fmt.Errorf("%w: %s", ErrConflict, strings.TrimSpace(string(rawBody)))
	default:
		return PaymentResponse{}, fmt.Errorf("%w: status=%d body=%s", ErrUnexpectedStatus, resp.StatusCode, strings.TrimSpace(string(rawBody)))
	}
}

func isTimeoutOrNetworkErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

