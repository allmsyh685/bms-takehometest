package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/handler"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
	"bimasakti-payment-adapter/internal/service"
)

const (
	testOutletToken = "token-outlet-001"
	testHMACSecret  = "bimasakti-scenario-secret"
)

// scenarioEnv isolates a dedicated SQLite DB (seeded with 1 outlet + 2 unpaid bills of Rp60.000)
// and real HTTP servers for both Mock Principal and Adapter (+ Callback) per test scenario.
type scenarioEnv struct {
	t          *testing.T
	repo       *repository.Repository
	mockSvc    *mockprincipal.Service
	mockSrv    *httptest.Server
	adapterSrv *httptest.Server
}

func newScenarioEnv(t *testing.T, principalTimeout time.Duration) *scenarioEnv {
	t.Helper()

	if principalTimeout <= 0 {
		principalTimeout = 2 * time.Second
	}

	dbPath := filepath.Join(t.TempDir(), "scenario.db")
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

	mockSvc := mockprincipal.New(testHMACSecret, "")
	mockSrv := httptest.NewServer(mockSvc.Handler())
	t.Cleanup(mockSrv.Close)

	pClient := principalclient.New(mockSrv.URL, principalTimeout)
	paySvc := service.NewPaymentService(repo, pClient)
	cbSvc := service.NewCallbackService(repo)
	cbHandler := handler.NewCallbackHandler(cbSvc, testHMACSecret)

	router := handler.NewRouter(handler.RouterDeps{
		Auth:            repo,
		PaymentService:  paySvc,
		CallbackHandler: cbHandler,
	})
	adapterSrv := httptest.NewServer(router)
	t.Cleanup(adapterSrv.Close)

	return &scenarioEnv{
		t:          t,
		repo:       repo,
		mockSvc:    mockSvc,
		mockSrv:    mockSrv,
		adapterSrv: adapterSrv,
	}
}

func (e *scenarioEnv) callbackURL() string {
	return e.adapterSrv.URL + "/callbacks/principal"
}

func (e *scenarioEnv) postPayment(token, idemKey, billID string, amount int64) (int, service.PaymentResult, string, error) {
	rawReq := fmt.Sprintf(`{"billId":%q,"amount":%d}`, billID, amount)
	code, rawResp, err := e.postPaymentRaw(token, idemKey, rawReq)
	if err != nil {
		return 0, service.PaymentResult{}, "", err
	}
	var res service.PaymentResult
	if code == http.StatusOK {
		_ = json.Unmarshal([]byte(rawResp), &res)
	}
	return code, res, rawResp, nil
}

func (e *scenarioEnv) postPaymentRaw(token, idemKey, rawJSON string) (int, string, error) {
	req, err := http.NewRequest(http.MethodPost, e.adapterSrv.URL+"/payments", bytes.NewBufferString(rawJSON))
	if err != nil {
		return 0, "", err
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
		return 0, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(body), nil
}

func (e *scenarioEnv) sendSignedCallback(payload mockprincipal.CallbackPayload) (int, service.CallbackResult, string, error) {
	code, body, err := e.mockSvc.SendCallback(context.Background(), e.callbackURL(), payload)
	if err != nil {
		return 0, service.CallbackResult{}, "", err
	}
	var res service.CallbackResult
	if code >= 200 && code < 300 {
		_ = json.Unmarshal(body, &res)
	}
	return code, res, string(body), nil
}

func (e *scenarioEnv) sendRawCallback(rawJSON, signature string) (int, string, error) {
	code, body, err := e.mockSvc.SendCallbackRaw(context.Background(), e.callbackURL(), []byte(rawJSON), signature)
	if err != nil {
		return 0, "", err
	}
	return code, string(body), nil
}

// assertMetrics verifies the 3 mandatory metrics required across all scenarios:
// transaction status in DB, number of final status transitions, and mock processed payment count.
func (e *scenarioEnv) assertMetrics(txID string, wantStatus domain.TransactionStatus, wantFinalTransitions int, wantMockProcessed int) {
	e.t.Helper()
	ctx := context.Background()

	txRecord, err := e.repo.GetTransactionByID(ctx, txID)
	if err != nil {
		e.t.Fatalf("GetTransactionByID(%s) failed: %v", txID, err)
	}
	if txRecord.Status != wantStatus {
		e.t.Fatalf("tx %s status mismatch: got %q, want %q", txID, txRecord.Status, wantStatus)
	}

	finalTransitions, err := e.repo.CountFinalTransitions(ctx, txID)
	if err != nil {
		e.t.Fatalf("CountFinalTransitions(%s) failed: %v", txID, err)
	}
	if finalTransitions != wantFinalTransitions {
		e.t.Fatalf("tx %s final transition count mismatch: got %d, want %d", txID, finalTransitions, wantFinalTransitions)
	}

	mockProcessed := e.mockSvc.ProcessedCount()
	if mockProcessed != wantMockProcessed {
		e.t.Fatalf("mock processed payment count mismatch: got %d, want %d", mockProcessed, wantMockProcessed)
	}

	e.t.Logf("verified tx=%s status=%s finalTransitions=%d mockProcessed=%d",
		txID, txRecord.Status, finalTransitions, mockProcessed)
}

// runConcurrently launches n goroutines synchronized on a start barrier so HTTP requests collide simultaneously.
func runConcurrently(n int, fn func(idx int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			fn(idx)
		}(i)
	}
	close(start)
	wg.Wait()
}

