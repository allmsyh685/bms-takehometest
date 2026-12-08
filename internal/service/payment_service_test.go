package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
	"bimasakti-payment-adapter/internal/service"
)

type serviceTestEnv struct {
	repo    *repository.Repository
	mockSvc *mockprincipal.Service
	mockSrv *httptest.Server
	paySvc  *service.PaymentService
}

func newServiceTestEnv(t *testing.T, principalTimeout time.Duration) *serviceTestEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "service_test.db")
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

	mockSvc := mockprincipal.New("test-secret", "")
	mockSrv := httptest.NewServer(mockSvc.Handler())
	t.Cleanup(mockSrv.Close)

	pClient := principalclient.New(mockSrv.URL, principalTimeout)
	paySvc := service.NewPaymentService(repo, pClient)

	return &serviceTestEnv{
		repo:    repo,
		mockSvc: mockSvc,
		mockSrv: mockSrv,
		paySvc:  paySvc,
	}
}

func TestPaymentService_PersistsPendingBeforeCallingPrincipal(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	ctx := context.Background()

	recordedCh := make(chan string, 1)
	releaseCh := make(chan struct{})
	env.mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:       mockprincipal.ModeHoldResponse,
		RecordedCh: recordedCh,
		ReleaseCh:  releaseCh,
	})

	resultCh := make(chan service.PaymentResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := env.paySvc.Pay(ctx, service.PaymentInput{
			OutletID:       "OUTLET-001",
			IdempotencyKey: "pay-db-first",
			BillID:         "BILL-001",
			Amount:         60000,
		})
		if err != nil {
			errCh <- err
			return
		}
		resultCh <- res
	}()

	// Right when Principal receives the request (before HTTP response is sent),
	// the transaction MUST already exist in SQLite with status PENDING.
	var ref string
	select {
	case ref = <-recordedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Principal to receive request")
	}

	txRecord, err := env.repo.GetTransactionByID(ctx, ref)
	if err != nil {
		t.Fatalf("expected transaction %q persisted before Principal response, got err: %v", ref, err)
	}
	if txRecord.Status != domain.StatusPending {
		t.Fatalf("expected pre-call status PENDING, got %q", txRecord.Status)
	}
	history, err := env.repo.ListStatusHistory(ctx, ref)
	if err != nil || len(history) != 1 || history[0].ToStatus != domain.StatusPending {
		t.Fatalf("expected 1 initial PENDING history entry, got len=%d err=%v", len(history), err)
	}

	close(releaseCh)

	select {
	case err := <-errCh:
		t.Fatalf("Pay failed: %v", err)
	case res := <-resultCh:
		if res.TransactionID != ref || res.Status != domain.StatusPending {
			t.Fatalf("unexpected Pay result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Pay result")
	}
}

func TestPaymentService_ConcurrentSameKey_AndPayloadConflict(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	ctx := context.Background()

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]service.PaymentResult, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = env.paySvc.Pay(ctx, service.PaymentInput{
				OutletID:       "OUTLET-001",
				IdempotencyKey: "pay-001",
				BillID:         "BILL-001",
				Amount:         60000,
			})
		}(i)
	}

	close(start)
	wg.Wait()

	var txID string
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if i == 0 {
			txID = results[i].TransactionID
		} else if results[i].TransactionID != txID {
			t.Fatalf("worker %d returned different transactionId %q (expected %q)", i, results[i].TransactionID, txID)
		}
	}

	if got := env.mockSvc.ProcessedCount(); got != 1 {
		t.Fatalf("expected Mock Principal ProcessedCount=1, got %d", got)
	}
	if got := env.mockSvc.RequestsReceived(); got != 1 {
		t.Fatalf("expected Mock Principal RequestsReceived=1 via singleflight, got %d", got)
	}

	// Reusing the same key for BILL-002 -> ErrIdempotencyConflict (409).
	_, err := env.paySvc.Pay(ctx, service.PaymentInput{
		OutletID:       "OUTLET-001",
		IdempotencyKey: "pay-001",
		BillID:         "BILL-002",
		Amount:         60000,
	})
	if !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict for BILL-002, got %v", err)
	}

	// Reusing the same key for BILL-001 with different positive amount -> ErrIdempotencyConflict (409, NOT 422!).
	_, err = env.paySvc.Pay(ctx, service.PaymentInput{
		OutletID:       "OUTLET-001",
		IdempotencyKey: "pay-001",
		BillID:         "BILL-001",
		Amount:         70000,
	})
	if !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict for different amount, got %v", err)
	}

	totalTx, err := env.repo.CountAllTransactions(ctx)
	if err != nil || totalTx != 1 {
		t.Fatalf("expected total DB transactions=1, got %d (err=%v)", totalTx, err)
	}
}

func TestPaymentService_ConcurrentSameBill_DifferentKeys(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	ctx := context.Background()

	const workers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = env.paySvc.Pay(ctx, service.PaymentInput{
				OutletID:       "OUTLET-001",
				IdempotencyKey: fmt.Sprintf("pay-diff-%d", idx),
				BillID:         "BILL-001",
				Amount:         60000,
			})
		}(i)
	}

	close(start)
	wg.Wait()

	var accepted, conflicted int
	for idx, err := range errs {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, domain.ErrBillAlreadyHasTransaction):
			conflicted++
		default:
			t.Fatalf("worker %d unexpected error: %v", idx, err)
		}
	}

	if accepted != 1 || conflicted != workers-1 {
		t.Fatalf("expected 1 accepted and %d conflicts, got accepted=%d conflicted=%d", workers-1, accepted, conflicted)
	}
	if got := env.mockSvc.ProcessedCount(); got != 1 {
		t.Fatalf("expected Mock Principal ProcessedCount=1, got %d", got)
	}
	if total, _ := env.repo.CountTransactionsByBillID(ctx, "BILL-001"); total != 1 {
		t.Fatalf("expected 1 DB transaction for BILL-001, got %d", total)
	}
}

func TestPaymentService_TimeoutAfterRecord_RetryWithSameReference(t *testing.T) {
	env := newServiceTestEnv(t, 80*time.Millisecond)
	ctx := context.Background()

	env.mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:                  mockprincipal.ModeTimeoutAfterRecord,
		TimeoutDelay:          400 * time.Millisecond,
		TimeoutRecordedStatus: domain.StatusSuccess,
	})

	// First attempt: Mock records SUCCESS then delays past Adapter's 80ms timeout.
	firstRes, err := env.paySvc.Pay(ctx, service.PaymentInput{
		OutletID:       "OUTLET-001",
		IdempotencyKey: "pay-timeout-1",
		BillID:         "BILL-001",
		Amount:         60000,
	})
	if err != nil {
		t.Fatalf("first Pay after timeout should return PENDING without error, got: %v", err)
	}
	if firstRes.Status != domain.StatusPending {
		t.Fatalf("expected PENDING after timeout, got %q", firstRes.Status)
	}

	txAfterTimeout, err := env.repo.GetTransactionByID(ctx, firstRes.TransactionID)
	if err != nil {
		t.Fatalf("GetTransactionByID failed: %v", err)
	}
	if txAfterTimeout.Status != domain.StatusPending || txAfterTimeout.DispatchStatus != domain.DispatchTimedOut {
		t.Fatalf("expected status=PENDING dispatch_status=TIMED_OUT, got %+v", txAfterTimeout)
	}
	if got := env.mockSvc.ProcessedCount(); got != 1 {
		t.Fatalf("expected Mock Principal ProcessedCount=1 after recorded timeout, got %d", got)
	}

	// Retry with same Idempotency-Key -> reuses same reference, gets SUCCESS.
	retryRes, err := env.paySvc.Pay(ctx, service.PaymentInput{
		OutletID:       "OUTLET-001",
		IdempotencyKey: "pay-timeout-1",
		BillID:         "BILL-001",
		Amount:         60000,
	})
	if err != nil {
		t.Fatalf("retry Pay failed: %v", err)
	}
	if retryRes.TransactionID != firstRes.TransactionID {
		t.Fatalf("retry must reuse reference %q, got %q", firstRes.TransactionID, retryRes.TransactionID)
	}
	if retryRes.Status != domain.StatusSuccess {
		t.Fatalf("expected SUCCESS after retry, got %q", retryRes.Status)
	}

	finalTransitions, err := env.repo.CountFinalTransitions(ctx, retryRes.TransactionID)
	if err != nil || finalTransitions != 1 {
		t.Fatalf("expected exactly 1 final transition, got %d (err=%v)", finalTransitions, err)
	}
	if got := env.mockSvc.ProcessedCount(); got != 1 {
		t.Fatalf("expected Mock Principal ProcessedCount to remain 1, got %d", got)
	}
}

func TestPaymentService_LatePendingDoesNotOverwriteFinalStatus(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	ctx := context.Background()

	recordedCh := make(chan string, 1)
	releaseCh := make(chan struct{})
	env.mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:       mockprincipal.ModeHoldResponse,
		RecordedCh: recordedCh,
		ReleaseCh:  releaseCh,
	})

	resultCh := make(chan service.PaymentResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := env.paySvc.Pay(ctx, service.PaymentInput{
			OutletID:       "OUTLET-001",
			IdempotencyKey: "pay-late-pending",
			BillID:         "BILL-001",
			Amount:         60000,
		})
		if err != nil {
			errCh <- err
			return
		}
		resultCh <- res
	}()

	var ref string
	select {
	case ref = <-recordedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Principal to record payment")
	}

	// Simulate callback finalizing transaction to SUCCESS while HTTP response is still held.
	err := env.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		ok, err := env.repo.TransitionFinalStatusTx(ctx, dbTx, ref, "BILL-001", domain.StatusSuccess, domain.SourceCallback, "EVT-EARLY")
		if err != nil || !ok {
			return fmt.Errorf("expected transition ok=true, err=%v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("simulate early callback failed: %v", err)
	}

	// Now release held PENDING HTTP response.
	close(releaseCh)

	select {
	case err := <-errCh:
		t.Fatalf("Pay failed: %v", err)
	case res := <-resultCh:
		if res.Status != domain.StatusSuccess {
			t.Fatalf("expected Pay to preserve SUCCESS when late PENDING arrives, got %q", res.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Pay completion")
	}

	txRecord, err := env.repo.GetTransactionByID(ctx, ref)
	if err != nil || txRecord.Status != domain.StatusSuccess {
		t.Fatalf("expected DB status to remain SUCCESS, got %+v (err=%v)", txRecord, err)
	}
	if count, _ := env.repo.CountFinalTransitions(ctx, ref); count != 1 {
		t.Fatalf("expected 1 final transition, got %d", count)
	}
}

