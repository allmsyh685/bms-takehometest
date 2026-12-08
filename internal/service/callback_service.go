package service

import (
	"context"
	"database/sql"
	"strings"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/repository"
)

// CallbackInput holds the verified callback payload received from Mock Principal.
type CallbackInput struct {
	EventID    string
	Reference  string
	Status     domain.TransactionStatus
	Amount     int64
	RawPayload string
}

// CallbackResult is returned by POST /callbacks/principal for valid signed callbacks.
type CallbackResult struct {
	TransactionID    string                   `json:"transactionId"`
	Status           domain.TransactionStatus `json:"status"`
	Outcome          domain.CallbackOutcome   `json:"outcome"`
	ConflictRecorded bool                     `json:"conflictRecorded,omitempty"`
}

// CallbackService handles cryptographically verified principal callbacks with atomic
// single-transition state updates, duplicate idempotency, and conflict auditing.
type CallbackService struct {
	repo *repository.Repository
}

// NewCallbackService constructs a CallbackService.
func NewCallbackService(repo *repository.Repository) *CallbackService {
	return &CallbackService{repo: repo}
}

// HandleCallback validates reference, final status, and amount, then applies the
// state transition, status history, callback audit, and (if conflicting) conflict
// record inside a single BEGIN IMMEDIATE database transaction.
func (s *CallbackService) HandleCallback(ctx context.Context, input CallbackInput) (CallbackResult, error) {
	input.EventID = strings.TrimSpace(input.EventID)
	input.Reference = strings.TrimSpace(input.Reference)

	if input.EventID == "" || input.Reference == "" || input.Amount <= 0 || !input.Status.IsFinal() {
		return CallbackResult{}, domain.ErrInvalidInput
	}

	var result CallbackResult

	err := s.repo.WithTx(ctx, func(dbTx *sql.Tx) error {
		txRecord, err := s.repo.GetTransactionByIDTx(ctx, dbTx, input.Reference)
		if err != nil {
			return err
		}

		if txRecord.Amount != input.Amount {
			return domain.ErrAmountMismatch
		}

		// Case 1: PENDING -> atomic transition to SUCCESS or FAILED + 1 final history row.
		if txRecord.Status == domain.StatusPending {
			transitioned, err := s.repo.TransitionFinalStatusTx(
				ctx,
				dbTx,
				txRecord.ID,
				txRecord.BillID,
				input.Status,
				domain.SourceCallback,
				input.EventID,
			)
			if err != nil {
				return err
			}
			if transitioned {
				if err := s.repo.InsertCallbackEventTx(ctx, dbTx, domain.CallbackEvent{
					EventID:       input.EventID,
					TransactionID: txRecord.ID,
					Status:        input.Status,
					Amount:        input.Amount,
					Outcome:       domain.CallbackOutcomeApplied,
				}); err != nil {
					return err
				}
				result = CallbackResult{
					TransactionID: txRecord.ID,
					Status:        input.Status,
					Outcome:       domain.CallbackOutcomeApplied,
				}
				return nil
			}

			// Reload if another transaction finalized concurrently (defensive for non-SQLite DBs).
			reloaded, err := s.repo.GetTransactionByIDTx(ctx, dbTx, input.Reference)
			if err != nil {
				return err
			}
			txRecord = reloaded
		}

		// Case 2: Already finalized with the SAME status -> idempotent duplicate (2xx, no new transition).
		if txRecord.Status == input.Status {
			if err := s.repo.InsertCallbackEventTx(ctx, dbTx, domain.CallbackEvent{
				EventID:       input.EventID,
				TransactionID: txRecord.ID,
				Status:        input.Status,
				Amount:        input.Amount,
				Outcome:       domain.CallbackOutcomeDuplicateIgnored,
			}); err != nil {
				return err
			}
			result = CallbackResult{
				TransactionID: txRecord.ID,
				Status:        txRecord.Status,
				Outcome:       domain.CallbackOutcomeDuplicateIgnored,
			}
			return nil
		}

		// Case 3: Already finalized with a DIFFERENT status -> preserve final status and record conflict for review.
		if err := s.repo.InsertTransactionConflictTx(ctx, dbTx, domain.TransactionConflict{
			TransactionID:  txRecord.ID,
			Source:         domain.SourceCallback,
			EventID:        input.EventID,
			CurrentStatus:  txRecord.Status,
			IncomingStatus: input.Status,
			RawPayload:     input.RawPayload,
		}); err != nil {
			return err
		}
		if err := s.repo.InsertCallbackEventTx(ctx, dbTx, domain.CallbackEvent{
			EventID:       input.EventID,
			TransactionID: txRecord.ID,
			Status:        input.Status,
			Amount:        input.Amount,
			Outcome:       domain.CallbackOutcomeConflictRecorded,
		}); err != nil {
			return err
		}

		result = CallbackResult{
			TransactionID:    txRecord.ID,
			Status:           txRecord.Status,
			Outcome:          domain.CallbackOutcomeConflictRecorded,
			ConflictRecorded: true,
		}
		return nil
	})
	if err != nil {
		return CallbackResult{}, err
	}

	return result, nil
}

