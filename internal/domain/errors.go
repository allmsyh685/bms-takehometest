package domain

import "errors"

var (
	ErrUnauthorized              = errors.New("unauthorized")
	ErrInvalidInput              = errors.New("invalid input")
	ErrBillNotFound              = errors.New("bill not found")
	ErrBillAccessDenied          = errors.New("bill does not belong to outlet")
	ErrAmountMismatch            = errors.New("amount does not match bill or transaction")
	ErrIdempotencyConflict       = errors.New("idempotency key already used with different payload")
	ErrBillAlreadyHasTransaction = errors.New("bill already has an accepted transaction")
	ErrTransactionNotFound       = errors.New("transaction not found")
	ErrAlreadyFinalized          = errors.New("transaction already in final status")
	ErrDuplicateFinalTransition  = errors.New("duplicate final status transition")
	ErrInvalidSignature          = errors.New("invalid signature")
)

