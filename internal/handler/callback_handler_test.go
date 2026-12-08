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

	"bimasakti-payment-adapter/internal/crypto"
	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/handler"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
	"bimasakti-payment-adapter/internal/service"
)

const testCallbackSecret = "test-callback-hmac-secret"

type callbackHandlerTestEnv struct {
	repo       *repository.Repository
	mockSvc    *mockprincipal.Service
	mockSrv    *httptest.Server
	adapterSrv *httptest.Server
}

func newCallbackHandlerTestEnv(t *testing.T) *callbackHandlerTestEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "cb_handler_test.db")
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

	mockSvc := mockprincipal.New(testCallbackSecret, "")
	mockSrv := httptest.NewServer(mockSvc.Handler())
	t.Cleanup(mockSrv.Close)

	pClient := principalclient.New(mockSrv.URL, 2*time.Second)
	paySvc := service.NewPaymentService(repo, pClient)
	cbSvc := service.NewCallbackService(repo)
	cbHandler := handler.NewCallbackHandler(cbSvc, testCallbackSecret)

	router := handler.NewRouter(handler.RouterDeps{
		Auth:            repo,
		PaymentService:  paySvc,
		CallbackHandler: cbHandler,
	})
	adapterSrv := httptest.NewServer(router)
	t.Cleanup(adapterSrv.Close)

	return &callbackHandlerTestEnv{
		repo:       repo,
		mockSvc:    mockSvc,
		mockSrv:    mockSrv,
		adapterSrv: adapterSrv,
	}
}

func (e *callbackHandlerTestEnv) createPayment(t *testing.T, idemKey, billID string) string {
	t.Helper()
	body := `{"billId":"` + billID + `","amount":60000}`
	req, err := http.NewRequest(http.MethodPost, e.adapterSrv.URL+"/payments", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("new payment request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer token-outlet-001")
	req.Header.Set("Idempotency-Key", idemKey)

	resp, err := e.adapterSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("do payment request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 creating payment, got %d", resp.StatusCode)
	}
	var res service.PaymentResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatalf("decode payment result: %v", err)
	}
	return res.TransactionID
}

func (e *callbackHandlerTestEnv) postCallbackRaw(t *testing.T, rawBody, signature string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.adapterSrv.URL+"/callbacks/principal", bytes.NewBufferString(rawBody))
	if err != nil {
		t.Fatalf("new callback request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-Signature", signature)
	}

	resp, err := e.adapterSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("do callback request: %v", err)
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestCallbackHandler_InvalidSignatureReferenceAndAmountRejected(t *testing.T) {
	env := newCallbackHandlerTestEnv(t)
	txID := env.createPayment(t, "pay-cb-invalid", "BILL-001")

	validPayload := `{"eventId":"EVT-1","reference":"` + txID + `","status":"FAILED","amount":60000}`
	validSig := crypto.SignHex([]byte(validPayload), testCallbackSecret)

	// 1. Missing signature -> 401.
	resp, _ := env.postCallbackRaw(t, validPayload, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing signature expected 401, got %d", resp.StatusCode)
	}

	// 2. Wrong signature -> 401.
	resp, _ = env.postCallbackRaw(t, validPayload, "deadbeef")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong signature expected 401, got %d", resp.StatusCode)
	}

	// 3. Tampered raw body (trailing space) with original signature -> 401.
	resp, _ = env.postCallbackRaw(t, validPayload+" ", validSig)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered body expected 401, got %d", resp.StatusCode)
	}

	// 4. Unknown reference (with valid signature) -> 404.
	unknownRefBody := `{"eventId":"EVT-2","reference":"TRX-UNKNOWN","status":"FAILED","amount":60000}`
	resp, _ = env.postCallbackRaw(t, unknownRefBody, crypto.SignHex([]byte(unknownRefBody), testCallbackSecret))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown reference expected 404, got %d", resp.StatusCode)
	}

	// 5. Amount mismatch (with valid signature) -> 400.
	wrongAmtBody := `{"eventId":"EVT-3","reference":"` + txID + `","status":"FAILED","amount":50000}`
	resp, _ = env.postCallbackRaw(t, wrongAmtBody, crypto.SignHex([]byte(wrongAmtBody), testCallbackSecret))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("amount mismatch expected 400, got %d", resp.StatusCode)
	}

	// 6. Non-final status PENDING (with valid signature) -> 400.
	nonFinalBody := `{"eventId":"EVT-4","reference":"` + txID + `","status":"PENDING","amount":60000}`
	resp, _ = env.postCallbackRaw(t, nonFinalBody, crypto.SignHex([]byte(nonFinalBody), testCallbackSecret))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-final status expected 400, got %d", resp.StatusCode)
	}

	// Transaction must remain PENDING with 0 final transitions.
	ctx := context.Background()
	txRecord, err := env.repo.GetTransactionByID(ctx, txID)
	if err != nil || txRecord.Status != domain.StatusPending {
		t.Fatalf("expected status to remain PENDING, got %+v (err=%v)", txRecord, err)
	}
	if count, _ := env.repo.CountFinalTransitions(ctx, txID); count != 0 {
		t.Fatalf("expected 0 final transitions, got %d", count)
	}
}

func TestCallbackHandler_ApplyDuplicateAndConflictOverHTTP(t *testing.T) {
	env := newCallbackHandlerTestEnv(t)
	ctx := context.Background()

	// Transaction 1 (BILL-001): apply FAILED, then send duplicate FAILED callbacks (same and different eventId).
	tx1 := env.createPayment(t, "pay-cb-dup", "BILL-001")
	code, body, err := env.mockSvc.SendCallback(ctx, env.adapterSrv.URL+"/callbacks/principal", mockprincipal.CallbackPayload{
		EventID:   "EVT-001",
		Reference: tx1,
		Status:    domain.StatusFailed,
		Amount:    60000,
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("first FAILED callback failed: code=%d body=%s err=%v", code, string(body), err)
	}

	for _, eventID := range []string{"EVT-001", "EVT-002"} {
		code, body, err = env.mockSvc.SendCallback(ctx, env.adapterSrv.URL+"/callbacks/principal", mockprincipal.CallbackPayload{
			EventID:   eventID,
			Reference: tx1,
			Status:    domain.StatusFailed,
			Amount:    60000,
		})
		if err != nil || code != http.StatusOK {
			t.Fatalf("duplicate callback(%s) expected 200, got code=%d body=%s err=%v", eventID, code, string(body), err)
		}
	}

	if count, _ := env.repo.CountFinalTransitions(ctx, tx1); count != 1 {
		t.Fatalf("expected exactly 1 final transition for %s, got %d", tx1, count)
	}

	// Transaction 2 (BILL-002): apply SUCCESS, then send valid conflicting FAILED callback.
	tx2 := env.createPayment(t, "pay-cb-conflict", "BILL-002")
	code, _, err = env.mockSvc.SendCallback(ctx, env.adapterSrv.URL+"/callbacks/principal", mockprincipal.CallbackPayload{
		EventID:   "EVT-S1",
		Reference: tx2,
		Status:    domain.StatusSuccess,
		Amount:    60000,
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("SUCCESS callback failed: code=%d err=%v", code, err)
	}

	code, body, err = env.mockSvc.SendCallback(ctx, env.adapterSrv.URL+"/callbacks/principal", mockprincipal.CallbackPayload{
		EventID:   "EVT-F1",
		Reference: tx2,
		Status:    domain.StatusFailed,
		Amount:    60000,
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("conflicting FAILED callback failed: code=%d body=%s err=%v", code, string(body), err)
	}
	var conflictResp service.CallbackResult
	if err := json.Unmarshal(body, &conflictResp); err != nil {
		t.Fatalf("unmarshal conflict response: %v", err)
	}
	if conflictResp.Status != domain.StatusSuccess || !conflictResp.ConflictRecorded {
		t.Fatalf("unexpected conflict HTTP response: %+v", conflictResp)
	}

	tx2Record, err := env.repo.GetTransactionByID(ctx, tx2)
	if err != nil || tx2Record.Status != domain.StatusSuccess {
		t.Fatalf("expected tx2 status to remain SUCCESS, got %+v (err=%v)", tx2Record, err)
	}
	if count, _ := env.repo.CountFinalTransitions(ctx, tx2); count != 1 {
		t.Fatalf("expected 1 final transition for tx2, got %d", count)
	}
	conflicts, err := env.repo.ListConflicts(ctx, tx2)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 recorded conflict for tx2, got %d (err=%v)", len(conflicts), err)
	}
}

