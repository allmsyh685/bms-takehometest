package service_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/service"
)

func createPendingTxForCallbackTest(t *testing.T, env *serviceTestEnv, txID, billID, idemKey string) {
	t.Helper()
	ctx := context.Background()
	err := env.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		return env.repo.CreateTransactionWithInitialHistoryTx(ctx, dbTx, domain.Transaction{
			ID:             txID,
			OutletID:       "OUTLET-001",
			BillID:         billID,
			IdempotencyKey: idemKey,
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchDispatched,
		})
	})
	if err != nil {
		t.Fatalf("seed pending transaction failed: %v", err)
	}
}

func TestCallbackService_ConcurrentSameFinalStatus(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	createPendingTxForCallbackTest(t, env, "TRX-CB-1", "BILL-001", "key-cb-1")

	cbSvc := service.NewCallbackService(env.repo)
	ctx := context.Background()

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]service.CallbackResult, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			eventID := fmt.Sprintf("EVT-CONC-%d", idx)
			results[idx], errs[idx] = cbSvc.HandleCallback(ctx, service.CallbackInput{
				EventID:    eventID,
				Reference:  "TRX-CB-1",
				Status:     domain.StatusFailed,
				Amount:     60000,
				RawPayload: fmt.Sprintf(`{"eventId":%q,"reference":"TRX-CB-1","status":"FAILED","amount":60000}`, eventID),
			})
		}(i)
	}

	close(start)
	wg.Wait()

	var appliedCount, dupCount int
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].Status != domain.StatusFailed {
			t.Fatalf("worker %d expected status FAILED, got %q", i, results[i].Status)
		}
		switch results[i].Outcome {
		case domain.CallbackOutcomeApplied:
			appliedCount++
		case domain.CallbackOutcomeDuplicateIgnored:
			dupCount++
		default:
			t.Fatalf("worker %d unexpected outcome %q", i, results[i].Outcome)
		}
	}

	if appliedCount != 1 || dupCount != workers-1 {
		t.Fatalf("expected 1 APPLIED and %d DUPLICATE_IGNORED, got applied=%d dup=%d", workers-1, appliedCount, dupCount)
	}

	// Additional sequential duplicate callback with new eventId must also succeed idempotently.
	dupRes, err := cbSvc.HandleCallback(ctx, service.CallbackInput{
		EventID:    "EVT-CONC-AFTER",
		Reference:  "TRX-CB-1",
		Status:     domain.StatusFailed,
		Amount:     60000,
		RawPayload: `{"eventId":"EVT-CONC-AFTER","reference":"TRX-CB-1","status":"FAILED","amount":60000}`,
	})
	if err != nil {
		t.Fatalf("subsequent duplicate callback failed: %v", err)
	}
	if dupRes.Outcome != domain.CallbackOutcomeDuplicateIgnored || dupRes.Status != domain.StatusFailed {
		t.Fatalf("unexpected duplicate result: %+v", dupRes)
	}

	finalTransitions, err := env.repo.CountFinalTransitions(ctx, "TRX-CB-1")
	if err != nil || finalTransitions != 1 {
		t.Fatalf("expected exactly 1 final transition, got %d (err=%v)", finalTransitions, err)
	}
}

func TestCallbackService_ConflictingFinalStatus_PreservesAndLogsConflict(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	createPendingTxForCallbackTest(t, env, "TRX-CB-2", "BILL-001", "key-cb-2")

	cbSvc := service.NewCallbackService(env.repo)
	ctx := context.Background()

	// Finalize to SUCCESS first.
	res1, err := cbSvc.HandleCallback(ctx, service.CallbackInput{
		EventID:    "EVT-SUCCESS",
		Reference:  "TRX-CB-2",
		Status:     domain.StatusSuccess,
		Amount:     60000,
		RawPayload: `{"eventId":"EVT-SUCCESS","reference":"TRX-CB-2","status":"SUCCESS","amount":60000}`,
	})
	if err != nil || res1.Status != domain.StatusSuccess || res1.Outcome != domain.CallbackOutcomeApplied {
		t.Fatalf("initial SUCCESS callback failed: res=%+v err=%v", res1, err)
	}

	// Send valid conflicting FAILED callback.
	conflictRaw := `{"eventId":"EVT-CONFLICT","reference":"TRX-CB-2","status":"FAILED","amount":60000}`
	res2, err := cbSvc.HandleCallback(ctx, service.CallbackInput{
		EventID:    "EVT-CONFLICT",
		Reference:  "TRX-CB-2",
		Status:     domain.StatusFailed,
		Amount:     60000,
		RawPayload: conflictRaw,
	})
	if err != nil {
		t.Fatalf("conflicting callback returned unexpected error: %v", err)
	}
	if res2.Status != domain.StatusSuccess || res2.Outcome != domain.CallbackOutcomeConflictRecorded || !res2.ConflictRecorded {
		t.Fatalf("unexpected conflict result: %+v", res2)
	}

	txRecord, err := env.repo.GetTransactionByID(ctx, "TRX-CB-2")
	if err != nil || txRecord.Status != domain.StatusSuccess {
		t.Fatalf("expected DB status to remain SUCCESS, got %+v (err=%v)", txRecord, err)
	}

	finalTransitions, err := env.repo.CountFinalTransitions(ctx, "TRX-CB-2")
	if err != nil || finalTransitions != 1 {
		t.Fatalf("expected final transitions to remain 1, got %d (err=%v)", finalTransitions, err)
	}

	conflicts, err := env.repo.ListConflicts(ctx, "TRX-CB-2")
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 recorded conflict, got %d (err=%v)", len(conflicts), err)
	}
	if conflicts[0].CurrentStatus != domain.StatusSuccess ||
		conflicts[0].IncomingStatus != domain.StatusFailed ||
		conflicts[0].EventID != "EVT-CONFLICT" ||
		conflicts[0].RawPayload != conflictRaw {
		t.Fatalf("unexpected conflict row: %+v", conflicts[0])
	}
}

func TestCallbackService_ValidationRejections(t *testing.T) {
	env := newServiceTestEnv(t, 2*time.Second)
	createPendingTxForCallbackTest(t, env, "TRX-CB-3", "BILL-001", "key-cb-3")

	cbSvc := service.NewCallbackService(env.repo)
	ctx := context.Background()

	cases := []struct {
		name    string
		input   service.CallbackInput
		wantErr error
	}{
		{
			name: "unknown reference",
			input: service.CallbackInput{
				EventID:   "EVT-1",
				Reference: "TRX-UNKNOWN",
				Status:    domain.StatusFailed,
				Amount:    60000,
			},
			wantErr: domain.ErrTransactionNotFound,
		},
		{
			name: "amount mismatch",
			input: service.CallbackInput{
				EventID:   "EVT-2",
				Reference: "TRX-CB-3",
				Status:    domain.StatusFailed,
				Amount:    50000,
			},
			wantErr: domain.ErrAmountMismatch,
		},
		{
			name: "non-final status PENDING",
			input: service.CallbackInput{
				EventID:   "EVT-3",
				Reference: "TRX-CB-3",
				Status:    domain.StatusPending,
				Amount:    60000,
			},
			wantErr: domain.ErrInvalidInput,
		},
		{
			name: "empty eventId",
			input: service.CallbackInput{
				EventID:   "",
				Reference: "TRX-CB-3",
				Status:    domain.StatusFailed,
				Amount:    60000,
			},
			wantErr: domain.ErrInvalidInput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cbSvc.HandleCallback(ctx, tc.input)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
		})
	}

	txRecord, err := env.repo.GetTransactionByID(ctx, "TRX-CB-3")
	if err != nil || txRecord.Status != domain.StatusPending {
		t.Fatalf("expected status to remain PENDING after invalid callbacks, got %+v (err=%v)", txRecord, err)
	}
	if count, _ := env.repo.CountFinalTransitions(ctx, "TRX-CB-3"); count != 0 {
		t.Fatalf("expected 0 final transitions, got %d", count)
	}
}

