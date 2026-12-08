package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/repository"
)

func setupTestRepo(t *testing.T) *repository.Repository {
	t.Helper()

	// Include a space in the path to verify URI encoding works on paths with spaces.
	dbPath := filepath.Join(t.TempDir(), "test dir", "adapter.db")
	db, err := repository.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	repo := repository.New(db)
	ctx := context.Background()
	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	if err := repo.Seed(ctx); err != nil {
		t.Fatalf("Seed failed: %v", err)
	}
	return repo
}

func TestMigrateAndSeed_IdempotentAndPragmas(t *testing.T) {
	repo := setupTestRepo(t)
	ctx := context.Background()

	// Verify WAL journal mode and foreign_keys pragma are active.
	var journalMode string
	if err := repo.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	var fkEnabled int
	if err := repo.DB().QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fkEnabled); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fkEnabled != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fkEnabled)
	}

	// Running Migrate and Seed a second time must be idempotent.
	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if err := repo.Seed(ctx); err != nil {
		t.Fatalf("second Seed failed: %v", err)
	}

	outlet, err := repo.GetOutletByToken(ctx, "token-outlet-001")
	if err != nil {
		t.Fatalf("GetOutletByToken failed: %v", err)
	}
	if outlet.ID != "OUTLET-001" {
		t.Fatalf("expected outlet OUTLET-001, got %q", outlet.ID)
	}

	for _, billID := range []string{"BILL-001", "BILL-002"} {
		bill, err := repo.GetBillByID(ctx, billID)
		if err != nil {
			t.Fatalf("GetBillByID(%s) failed: %v", billID, err)
		}
		if bill.OutletID != "OUTLET-001" || bill.Amount != 60000 || bill.Status != domain.BillStatusUnpaid {
			t.Fatalf("unexpected seeded bill %s: %+v", billID, bill)
		}
	}
}

func TestConstraint_UniqueOutletIdempotencyKey(t *testing.T) {
	repo := setupTestRepo(t)
	ctx := context.Background()

	err := repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-001",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-001",
			IdempotencyKey: "pay-001",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if err != nil {
		t.Fatalf("first transaction insert failed: %v", err)
	}

	// Inserting a second transaction with the same (outlet_id, idempotency_key) must fail.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-002",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-002",
			IdempotencyKey: "pay-001",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if !errors.Is(err, domain.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
}

func TestConstraint_UniqueActiveBillTransaction(t *testing.T) {
	repo := setupTestRepo(t)
	ctx := context.Background()

	// Insert first PENDING transaction for BILL-001.
	err := repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-001",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-001",
			IdempotencyKey: "pay-001",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if err != nil {
		t.Fatalf("first insert failed: %v", err)
	}

	// Second PENDING transaction for BILL-001 with a different key must be rejected by uq_transactions_active_bill.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-002",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-001",
			IdempotencyKey: "pay-002",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if !errors.Is(err, domain.ErrBillAlreadyHasTransaction) {
		t.Fatalf("expected ErrBillAlreadyHasTransaction for PENDING bill, got %v", err)
	}

	// Transition TRX-001 to SUCCESS; BILL-001 must still reject new transactions.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		transitioned, err := repo.TransitionFinalStatusTx(ctx, tx, "TRX-001", "BILL-001", domain.StatusSuccess, domain.SourceCallback, "EVT-001")
		if err != nil {
			return err
		}
		if !transitioned {
			t.Fatalf("expected transition to succeed")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transition to SUCCESS failed: %v", err)
	}

	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-003",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-001",
			IdempotencyKey: "pay-003",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if !errors.Is(err, domain.ErrBillAlreadyHasTransaction) {
		t.Fatalf("expected ErrBillAlreadyHasTransaction for SUCCESS bill, got %v", err)
	}

	// Verify that a FAILED transaction on BILL-002 does NOT block a subsequent new attempt.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		if err := repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-004",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-002",
			IdempotencyKey: "pay-004",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		}); err != nil {
			return err
		}
		_, err := repo.TransitionFinalStatusTx(ctx, tx, "TRX-004", "BILL-002", domain.StatusFailed, domain.SourceCallback, "EVT-002")
		return err
	})
	if err != nil {
		t.Fatalf("failed setup on BILL-002: %v", err)
	}

	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-005",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-002",
			IdempotencyKey: "pay-005",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if err != nil {
		t.Fatalf("expected new attempt after FAILED to succeed, got %v", err)
	}
}

func TestConstraint_SingleFinalTransitionHistory(t *testing.T) {
	repo := setupTestRepo(t)
	ctx := context.Background()

	err := repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
			ID:             "TRX-FINAL-1",
			OutletID:       "OUTLET-001",
			BillID:         "BILL-001",
			IdempotencyKey: "pay-final-1",
			Amount:         60000,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		})
	})
	if err != nil {
		t.Fatalf("create tx failed: %v", err)
	}

	// First final transition succeeds atomically.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		ok, err := repo.TransitionFinalStatusTx(ctx, tx, "TRX-FINAL-1", "BILL-001", domain.StatusSuccess, domain.SourceCallback, "EVT-1")
		if err != nil {
			return err
		}
		if !ok {
			t.Fatalf("expected first transition to return ok=true")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("first transition failed: %v", err)
	}

	// Second TransitionFinalStatusTx returns ok=false without error and without inserting history.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		ok, err := repo.TransitionFinalStatusTx(ctx, tx, "TRX-FINAL-1", "BILL-001", domain.StatusFailed, domain.SourceCallback, "EVT-2")
		if err != nil {
			return err
		}
		if ok {
			t.Fatalf("expected second transition to return ok=false")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("second transition call errored: %v", err)
	}

	// Direct attempt to insert a second final row in transaction_status_history must be blocked by DB index.
	err = repo.WithTx(ctx, func(tx *sql.Tx) error {
		return repo.InsertStatusHistoryTx(ctx, tx, domain.StatusHistory{
			TransactionID: "TRX-FINAL-1",
			FromStatus:    string(domain.StatusSuccess),
			ToStatus:      domain.StatusFailed,
			Source:        domain.SourceCallback,
			EventID:       "EVT-BAD",
		})
	})
	if !errors.Is(err, domain.ErrDuplicateFinalTransition) {
		t.Fatalf("expected ErrDuplicateFinalTransition from DB index, got %v", err)
	}

	finalCount, err := repo.CountFinalTransitions(ctx, "TRX-FINAL-1")
	if err != nil {
		t.Fatalf("CountFinalTransitions failed: %v", err)
	}
	if finalCount != 1 {
		t.Fatalf("expected exactly 1 final transition, got %d", finalCount)
	}

	bill, err := repo.GetBillByID(ctx, "BILL-001")
	if err != nil {
		t.Fatalf("GetBillByID failed: %v", err)
	}
	if bill.Status != domain.BillStatusPaid {
		t.Fatalf("expected BILL-001 to be PAID, got %q", bill.Status)
	}
}

func TestConcurrentInserts_SameBillDifferentKeys(t *testing.T) {
	repo := setupTestRepo(t)
	ctx := context.Background()

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = repo.WithTx(ctx, func(tx *sql.Tx) error {
				return repo.CreateTransactionWithInitialHistoryTx(ctx, tx, domain.Transaction{
					ID:             fmt.Sprintf("TRX-CONC-%d", idx),
					OutletID:       "OUTLET-001",
					BillID:         "BILL-001",
					IdempotencyKey: fmt.Sprintf("key-conc-%d", idx),
					Amount:         60000,
					Status:         domain.StatusPending,
					DispatchStatus: domain.DispatchInit,
				})
			})
		}(i)
	}

	close(start)
	wg.Wait()

	var succeeded, rejected int
	for idx, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, domain.ErrBillAlreadyHasTransaction):
			rejected++
		default:
			t.Errorf("worker %d returned unexpected error (possible SQLITE_BUSY): %v", idx, err)
		}
	}

	if succeeded != 1 || rejected != workers-1 {
		t.Fatalf("expected 1 success and %d bill conflicts, got success=%d rejected=%d", workers-1, succeeded, rejected)
	}

	total, err := repo.CountTransactionsByBillID(ctx, "BILL-001")
	if err != nil {
		t.Fatalf("CountTransactionsByBillID failed: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected exactly 1 transaction in DB for BILL-001, got %d", total)
	}
}

