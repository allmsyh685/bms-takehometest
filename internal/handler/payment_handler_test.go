package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/handler"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
	"bimasakti-payment-adapter/internal/service"
)

type handlerTestEnv struct {
	repo       *repository.Repository
	mockSvc    *mockprincipal.Service
	mockSrv    *httptest.Server
	adapterSrv *httptest.Server
}

func newHandlerTestEnv(t *testing.T) *handlerTestEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "handler_test.db")
	db, err := repository.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := repository.New(db)
	ctx := context.Background()
	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	if err := repo.Seed(ctx); err != nil {
		t.Fatalf("Seed failed: %v", err)
	}

	// Add a second outlet so we can test cross-outlet bill access denial (403).
	if _, err := repo.DB().ExecContext(ctx,
		`INSERT INTO outlets (id, name, api_token) VALUES ('OUTLET-002', 'Outlet Lain', 'token-outlet-002')`); err != nil {
		t.Fatalf("insert second outlet failed: %v", err)
	}

	mockSvc := mockprincipal.New("test-secret", "")
	mockSrv := httptest.NewServer(mockSvc.Handler())
	t.Cleanup(mockSrv.Close)

	pClient := principalclient.New(mockSrv.URL, 2*time.Second)
	paySvc := service.NewPaymentService(repo, pClient)

	router := handler.NewRouter(handler.RouterDeps{
		Auth:           repo,
		PaymentService: paySvc,
	})
	adapterSrv := httptest.NewServer(router)
	t.Cleanup(adapterSrv.Close)

	return &handlerTestEnv{
		repo:       repo,
		mockSvc:    mockSvc,
		mockSrv:    mockSrv,
		adapterSrv: adapterSrv,
	}
}

func (e *handlerTestEnv) postPayment(t *testing.T, token, idemKey, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.adapterSrv.URL+"/payments", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}

	resp, err := e.adapterSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestPaymentHandler_ValidationRejectsWithoutCallingPrincipal(t *testing.T) {
	env := newHandlerTestEnv(t)

	cases := []struct {
		name       string
		token      string
		idemKey    string
		body       string
		wantStatus int
	}{
		{"missing token", "", "k-1", `{"billId":"BILL-001","amount":60000}`, http.StatusUnauthorized},
		{"invalid token", "invalid-token", "k-2", `{"billId":"BILL-001","amount":60000}`, http.StatusUnauthorized},
		{"missing idempotency key", "token-outlet-001", "", `{"billId":"BILL-001","amount":60000}`, http.StatusBadRequest},
		{"amount zero", "token-outlet-001", "k-3", `{"billId":"BILL-001","amount":0}`, http.StatusBadRequest},
		{"amount negative", "token-outlet-001", "k-4", `{"billId":"BILL-001","amount":-1000}`, http.StatusBadRequest},
		{"amount float", "token-outlet-001", "k-5", `{"billId":"BILL-001","amount":60000.5}`, http.StatusBadRequest},
		{"amount mismatch", "token-outlet-001", "k-6", `{"billId":"BILL-001","amount":50000}`, http.StatusUnprocessableEntity},
		{"unknown bill", "token-outlet-001", "k-7", `{"billId":"BILL-999","amount":60000}`, http.StatusNotFound},
		{"wrong outlet bill", "token-outlet-002", "k-8", `{"billId":"BILL-001","amount":60000}`, http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := env.postPayment(t, tc.token, tc.idemKey, tc.body)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("expected status %d, got %d (body=%s)", tc.wantStatus, resp.StatusCode, string(body))
			}
		})
	}

	if got := env.mockSvc.RequestsReceived(); got != 0 {
		t.Fatalf("expected 0 requests forwarded to Principal, got %d", got)
	}
	if got := env.mockSvc.ProcessedCount(); got != 0 {
		t.Fatalf("expected 0 processed payments in Principal, got %d", got)
	}
}

func TestPaymentHandler_IdempotencyReplayAndConflicts(t *testing.T) {
	env := newHandlerTestEnv(t)

	// 1. Valid payment -> 200 OK.
	resp1, body1 := env.postPayment(t, "token-outlet-001", "pay-001", `{"billId":"BILL-001","amount":60000}`)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d (body=%s)", resp1.StatusCode, string(body1))
	}
	var res1 service.PaymentResult
	if err := json.Unmarshal(body1, &res1); err != nil {
		t.Fatalf("unmarshal resp1: %v", err)
	}
	if res1.TransactionID == "" || res1.Status != domain.StatusPending {
		t.Fatalf("unexpected resp1: %+v", res1)
	}

	// 2. Replay same key + same payload -> 200 OK, identical transactionId.
	resp2, body2 := env.postPayment(t, "token-outlet-001", "pay-001", `{"billId":"BILL-001","amount":60000}`)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on replay, got %d", resp2.StatusCode)
	}
	var res2 service.PaymentResult
	if err := json.Unmarshal(body2, &res2); err != nil {
		t.Fatalf("unmarshal resp2: %v", err)
	}
	if res2.TransactionID != res1.TransactionID || res2.Status != domain.StatusPending {
		t.Fatalf("replay mismatch: got %+v, want %+v", res2, res1)
	}

	// 3. Same key + different billId -> 409 Conflict.
	resp3, _ := env.postPayment(t, "token-outlet-001", "pay-001", `{"billId":"BILL-002","amount":60000}`)
	if resp3.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for different billId, got %d", resp3.StatusCode)
	}

	// 4. Same key + same billId with different amount -> 409 Conflict.
	resp4, _ := env.postPayment(t, "token-outlet-001", "pay-001", `{"billId":"BILL-001","amount":70000}`)
	if resp4.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for different amount with same key, got %d", resp4.StatusCode)
	}

	// 5. Same billId + different key -> 409 Conflict.
	resp5, _ := env.postPayment(t, "token-outlet-001", "pay-002", `{"billId":"BILL-001","amount":60000}`)
	if resp5.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for same bill with new key, got %d", resp5.StatusCode)
	}

	if got := env.mockSvc.ProcessedCount(); got != 1 {
		t.Fatalf("expected Mock Principal ProcessedCount=1, got %d", got)
	}
}

