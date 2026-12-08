package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sync/singleflight"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
)

// PrincipalClient abstracts the outbound HTTP call from Adapter to Mock Principal.
type PrincipalClient interface {
	Pay(ctx context.Context, req principalclient.PaymentRequest) (principalclient.PaymentResponse, error)
}

// PaymentInput holds validated inputs for POST /payments.
type PaymentInput struct {
	OutletID       string
	IdempotencyKey string
	BillID         string
	Amount         int64
}

// PaymentResult is the response contract returned by POST /payments.
type PaymentResult struct {
	TransactionID string                   `json:"transactionId"`
	Status        domain.TransactionStatus `json:"status"`
}

// PaymentService orchestrates payment validation, idempotency, single-transaction-per-bill
// enforcement, DB-first PENDING persistence, singleflight outbound dispatch, and retry handling.
type PaymentService struct {
	repo      *repository.Repository
	principal PrincipalClient
	sf        singleflight.Group
}

// NewPaymentService constructs a PaymentService.
func NewPaymentService(repo *repository.Repository, principal PrincipalClient) *PaymentService {
	return &PaymentService{
		repo:      repo,
		principal: principal,
	}
}

// Pay executes the 3-phase payment workflow without holding any DB transaction across HTTP I/O:
//  1. Pre-Call DB TX (BEGIN IMMEDIATE): idempotency lookup, bill/amount validation, PENDING insert.
//  2. Outbound HTTP Call (guarded by singleflight per transactionId): call Mock Principal.
//  3. Post-Call DB TX (BEGIN IMMEDIATE): update dispatch_status or apply atomic final transition.
func (s *PaymentService) Pay(ctx context.Context, input PaymentInput) (PaymentResult, error) {
	input.OutletID = strings.TrimSpace(input.OutletID)
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	input.BillID = strings.TrimSpace(input.BillID)

	if input.OutletID == "" {
		return PaymentResult{}, domain.ErrUnauthorized
	}
	if input.IdempotencyKey == "" || input.BillID == "" || input.Amount <= 0 {
		return PaymentResult{}, domain.ErrInvalidInput
	}

	// Phase 1: Pre-Call DB Transaction (commits PENDING + initial history BEFORE calling Principal).
	txRecord, err := s.reserveOrLoadTransaction(ctx, input)
	if err != nil {
		return PaymentResult{}, err
	}

	// Phase 2: Skip outbound call if transaction is already final or already cleanly dispatched.
	if txRecord.Status.IsFinal() {
		return PaymentResult{
			TransactionID: txRecord.ID,
			Status:        txRecord.Status,
		}, nil
	}
	if txRecord.Status == domain.StatusPending && txRecord.DispatchStatus == domain.DispatchDispatched {
		return PaymentResult{
			TransactionID: txRecord.ID,
			Status:        domain.StatusPending,
		}, nil
	}

	// Dispatch (or retry after timeout) using singleflight keyed by transactionId so
	// concurrent identical requests trigger at most one outbound HTTP call to Principal.
	return s.dispatchViaSingleflight(ctx, txRecord.ID)
}

func (s *PaymentService) reserveOrLoadTransaction(ctx context.Context, input PaymentInput) (domain.Transaction, error) {
	var record domain.Transaction

	err := s.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		// Step 1: Check existing (outlet_id, idempotency_key) FIRST so reusing a key with a
		// different positive amount or different billId always yields 409 Conflict.
		existing, err := s.repo.GetTransactionByIdempotencyKeyTx(ctx, dbTx, input.OutletID, input.IdempotencyKey)
		if err == nil {
			if existing.BillID != input.BillID || existing.Amount != input.Amount {
				return domain.ErrIdempotencyConflict
			}
			record = existing
			return nil
		}
		if !errors.Is(err, domain.ErrTransactionNotFound) {
			return err
		}

		// Step 2: Brand-new key — validate bill existence, outlet ownership, and exact amount.
		bill, err := s.repo.GetBillByIDTx(ctx, dbTx, input.BillID)
		if err != nil {
			return err
		}
		if bill.OutletID != input.OutletID {
			return domain.ErrBillAccessDenied
		}
		if bill.Amount != input.Amount {
			return domain.ErrAmountMismatch
		}

		// Step 3: Persist PENDING transaction + initial status history before outbound call.
		ref, err := generateReference()
		if err != nil {
			return err
		}

		newTx := domain.Transaction{
			ID:             ref,
			OutletID:       input.OutletID,
			BillID:         input.BillID,
			IdempotencyKey: input.IdempotencyKey,
			Amount:         input.Amount,
			Status:         domain.StatusPending,
			DispatchStatus: domain.DispatchInit,
		}
		if err := s.repo.CreateTransactionWithInitialHistoryTx(ctx, dbTx, newTx); err != nil {
			// Defensive fallback in case of concurrent insert on non-serialized DB backends.
			if errors.Is(err, domain.ErrIdempotencyConflict) {
				reloaded, reloadErr := s.repo.GetTransactionByIdempotencyKeyTx(ctx, dbTx, input.OutletID, input.IdempotencyKey)
				if reloadErr != nil {
					return reloadErr
				}
				if reloaded.BillID != input.BillID || reloaded.Amount != input.Amount {
					return domain.ErrIdempotencyConflict
				}
				record = reloaded
				return nil
			}
			return err
		}

		record = newTx
		return nil
	})
	if err != nil {
		return domain.Transaction{}, err
	}
	return record, nil
}

func (s *PaymentService) dispatchViaSingleflight(ctx context.Context, txID string) (PaymentResult, error) {
	// Detach caller cancellation so one cancelled duplicate request cannot abort a
	// shared singleflight HTTP call; PrincipalClient's own timeout bounds the call.
	opCtx := context.WithoutCancel(ctx)

	val, err, _ := s.sf.Do(txID, func() (any, error) {
		current, err := s.repo.GetTransactionByID(opCtx, txID)
		if err != nil {
			return PaymentResult{}, err
		}
		if current.Status.IsFinal() {
			return PaymentResult{TransactionID: current.ID, Status: current.Status}, nil
		}
		if current.Status == domain.StatusPending && current.DispatchStatus == domain.DispatchDispatched {
			return PaymentResult{TransactionID: current.ID, Status: domain.StatusPending}, nil
		}

		resp, callErr := s.principal.Pay(opCtx, principalclient.PaymentRequest{
			Reference: current.ID,
			BillID:    current.BillID,
			Amount:    current.Amount,
		})
		if callErr != nil {
			if errors.Is(callErr, principalclient.ErrTimeout) {
				return s.handlePrincipalTimeout(opCtx, current.ID)
			}
			return PaymentResult{}, callErr
		}

		return s.applyPrincipalResponse(opCtx, current.ID, resp)
	})
	if err != nil {
		return PaymentResult{}, err
	}
	return val.(PaymentResult), nil
}

func (s *PaymentService) handlePrincipalTimeout(ctx context.Context, txID string) (PaymentResult, error) {
	var latestStatus domain.TransactionStatus

	err := s.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		latest, err := s.repo.GetTransactionByIDTx(ctx, dbTx, txID)
		if err != nil {
			return err
		}
		latestStatus = latest.Status
		if latest.Status == domain.StatusPending {
			return s.repo.UpdateDispatchStatusTx(ctx, dbTx, txID, domain.DispatchTimedOut)
		}
		return nil
	})
	if err != nil {
		return PaymentResult{}, err
	}

	return PaymentResult{
		TransactionID: txID,
		Status:        latestStatus,
	}, nil
}

func (s *PaymentService) applyPrincipalResponse(ctx context.Context, txID string, resp principalclient.PaymentResponse) (PaymentResult, error) {
	var finalStatus domain.TransactionStatus

	err := s.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		latest, err := s.repo.GetTransactionByIDTx(ctx, dbTx, txID)
		if err != nil {
			return err
		}

		if resp.Status == domain.StatusPending {
			if latest.Status == domain.StatusPending {
				if err := s.repo.UpdateDispatchStatusTx(ctx, dbTx, txID, domain.DispatchDispatched); err != nil {
					return err
				}
				finalStatus = domain.StatusPending
				return nil
			}
			// Late PENDING response arrived after callback already finalized the transaction.
			finalStatus = latest.Status
			return nil
		}

		// Principal returned a final status (SUCCESS or FAILED).
		if latest.Status == domain.StatusPending {
			transitioned, err := s.repo.TransitionFinalStatusTx(
				ctx,
				dbTx,
				latest.ID,
				latest.BillID,
				resp.Status,
				domain.SourcePrincipalSync,
				"",
			)
			if err != nil {
				return err
			}
			if transitioned {
				finalStatus = resp.Status
				return nil
			}
			reloaded, err := s.repo.GetTransactionByIDTx(ctx, dbTx, txID)
			if err != nil {
				return err
			}
			latest = reloaded
		}

		// Already finalized — never overwrite final status.
		finalStatus = latest.Status
		if latest.Status != resp.Status {
			return s.repo.InsertTransactionConflictTx(ctx, dbTx, domain.TransactionConflict{
				TransactionID:  latest.ID,
				Source:         domain.SourcePrincipalSync,
				CurrentStatus:  latest.Status,
				IncomingStatus: resp.Status,
				RawPayload:     resp.RawBody,
			})
		}
		return nil
	})
	if err != nil {
		return PaymentResult{}, err
	}

	return PaymentResult{
		TransactionID: txID,
		Status:        finalStatus,
	}, nil
}

func generateReference() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate transaction reference: %w", err)
	}
	return "TRX-" + strings.ToUpper(hex.EncodeToString(buf[:])), nil
}

