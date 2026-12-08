package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/migrations"
	"bimasakti-payment-adapter/seed"
)

// Repository encapsulates relational database access for the payment adapter.
type Repository struct {
	db *sql.DB
}

// New constructs a Repository backed by the given *sql.DB.
func New(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// DB exposes the underlying *sql.DB for low-level inspection when needed.
func (r *Repository) DB() *sql.DB {
	return r.db
}

// Migrate applies the relational schema idempotently.
func (r *Repository) Migrate(ctx context.Context) error {
	if _, err := r.db.ExecContext(ctx, migrations.InitSQL); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// Seed loads the default fixture data (1 outlet, 2 unpaid bills of Rp60.000) idempotently.
func (r *Repository) Seed(ctx context.Context) error {
	if _, err := r.db.ExecContext(ctx, seed.DefaultSQL); err != nil {
		return fmt.Errorf("run seed: %w", err)
	}
	return nil
}

// GetOutletByToken looks up an outlet by its bearer API token.
func (r *Repository) GetOutletByToken(ctx context.Context, token string) (domain.Outlet, error) {
	var o domain.Outlet
	err := r.db.QueryRowContext(ctx,
		`SELECT id, name, api_token, created_at FROM outlets WHERE api_token = ?`,
		token,
	).Scan(&o.ID, &o.Name, &o.APIToken, &o.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Outlet{}, domain.ErrUnauthorized
	}
	if err != nil {
		return domain.Outlet{}, fmt.Errorf("get outlet by token: %w", err)
	}
	return o, nil
}

// GetBillByID retrieves a bill outside of a transaction.
func (r *Repository) GetBillByID(ctx context.Context, billID string) (domain.Bill, error) {
	return scanBill(r.db.QueryRowContext(ctx,
		`SELECT id, outlet_id, amount, status, created_at, updated_at FROM bills WHERE id = ?`,
		billID,
	))
}

// GetBillByIDTx retrieves a bill inside an active transaction.
func (r *Repository) GetBillByIDTx(ctx context.Context, tx *sql.Tx, billID string) (domain.Bill, error) {
	return scanBill(tx.QueryRowContext(ctx,
		`SELECT id, outlet_id, amount, status, created_at, updated_at FROM bills WHERE id = ?`,
		billID,
	))
}

func scanBill(row *sql.Row) (domain.Bill, error) {
	var b domain.Bill
	var status string
	err := row.Scan(&b.ID, &b.OutletID, &b.Amount, &status, &b.CreatedAt, &b.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Bill{}, domain.ErrBillNotFound
	}
	if err != nil {
		return domain.Bill{}, fmt.Errorf("scan bill: %w", err)
	}
	b.Status = domain.BillStatus(status)
	return b, nil
}

// MarkBillPaidTx updates a bill's status to PAID inside an active transaction.
func (r *Repository) MarkBillPaidTx(ctx context.Context, tx *sql.Tx, billID string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE bills SET status = 'PAID', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?`,
		billID,
	)
	if err != nil {
		return fmt.Errorf("mark bill paid: %w", err)
	}
	return nil
}

// GetTransactionByID retrieves a transaction by its ID / reference.
func (r *Repository) GetTransactionByID(ctx context.Context, txID string) (domain.Transaction, error) {
	return scanTransaction(r.db.QueryRowContext(ctx,
		`SELECT id, outlet_id, bill_id, idempotency_key, amount, status, dispatch_status, created_at, updated_at
		 FROM transactions WHERE id = ?`,
		txID,
	))
}

// GetTransactionByIDTx retrieves a transaction by its ID / reference inside a transaction.
func (r *Repository) GetTransactionByIDTx(ctx context.Context, tx *sql.Tx, txID string) (domain.Transaction, error) {
	return scanTransaction(tx.QueryRowContext(ctx,
		`SELECT id, outlet_id, bill_id, idempotency_key, amount, status, dispatch_status, created_at, updated_at
		 FROM transactions WHERE id = ?`,
		txID,
	))
}

// GetTransactionByIdempotencyKeyTx retrieves a transaction scoped to (outlet_id, idempotency_key).
func (r *Repository) GetTransactionByIdempotencyKeyTx(ctx context.Context, tx *sql.Tx, outletID, idempotencyKey string) (domain.Transaction, error) {
	return scanTransaction(tx.QueryRowContext(ctx,
		`SELECT id, outlet_id, bill_id, idempotency_key, amount, status, dispatch_status, created_at, updated_at
		 FROM transactions WHERE outlet_id = ? AND idempotency_key = ?`,
		outletID, idempotencyKey,
	))
}

func scanTransaction(row *sql.Row) (domain.Transaction, error) {
	var t domain.Transaction
	var status, dispatchStatus string
	err := row.Scan(
		&t.ID, &t.OutletID, &t.BillID, &t.IdempotencyKey, &t.Amount,
		&status, &dispatchStatus, &t.CreatedAt, &t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Transaction{}, domain.ErrTransactionNotFound
	}
	if err != nil {
		return domain.Transaction{}, fmt.Errorf("scan transaction: %w", err)
	}
	t.Status = domain.TransactionStatus(status)
	t.DispatchStatus = domain.DispatchStatus(dispatchStatus)
	return t, nil
}

// CreateTransactionWithInitialHistoryTx persists a new transaction and its initial
// PENDING status history row in the same database transaction.
func (r *Repository) CreateTransactionWithInitialHistoryTx(ctx context.Context, tx *sql.Tx, t domain.Transaction) error {
	if t.Status == "" {
		t.Status = domain.StatusPending
	}
	if t.DispatchStatus == "" {
		t.DispatchStatus = domain.DispatchInit
	}

	_, err := tx.ExecContext(ctx,
		`INSERT INTO transactions (id, outlet_id, bill_id, idempotency_key, amount, status, dispatch_status)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.OutletID, t.BillID, t.IdempotencyKey, t.Amount, string(t.Status), string(t.DispatchStatus),
	)
	if err != nil {
		return classifyConstraintError(err)
	}

	if err := r.InsertStatusHistoryTx(ctx, tx, domain.StatusHistory{
		TransactionID: t.ID,
		FromStatus:    "",
		ToStatus:      t.Status,
		Source:        domain.SourceInit,
	}); err != nil {
		return err
	}

	return nil
}

// UpdateDispatchStatusTx updates dispatch_status while the transaction is still PENDING.
func (r *Repository) UpdateDispatchStatusTx(ctx context.Context, tx *sql.Tx, txID string, dispatchStatus domain.DispatchStatus) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE transactions
		 SET dispatch_status = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		 WHERE id = ? AND status = 'PENDING'`,
		string(dispatchStatus), txID,
	)
	if err != nil {
		return fmt.Errorf("update dispatch status: %w", err)
	}
	return nil
}

// TransitionFinalStatusTx atomically moves a PENDING transaction to a final status
// (SUCCESS or FAILED), inserts exactly one final status history row, and marks the
// bill PAID when transitioning to SUCCESS. Returns transitioned=false if the
// transaction was already in a final status.
func (r *Repository) TransitionFinalStatusTx(
	ctx context.Context,
	tx *sql.Tx,
	txID string,
	billID string,
	toStatus domain.TransactionStatus,
	source domain.TransitionSource,
	eventID string,
) (bool, error) {
	if !toStatus.IsFinal() {
		return false, fmt.Errorf("%w: target status %q is not final", domain.ErrInvalidInput, toStatus)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE transactions
		 SET status = ?, dispatch_status = 'DISPATCHED', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
		 WHERE id = ? AND status = 'PENDING'`,
		string(toStatus), txID,
	)
	if err != nil {
		return false, classifyConstraintError(err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		return false, nil
	}

	if err := r.InsertStatusHistoryTx(ctx, tx, domain.StatusHistory{
		TransactionID: txID,
		FromStatus:    string(domain.StatusPending),
		ToStatus:      toStatus,
		Source:        source,
		EventID:       eventID,
	}); err != nil {
		return false, err
	}

	if toStatus == domain.StatusSuccess && billID != "" {
		if err := r.MarkBillPaidTx(ctx, tx, billID); err != nil {
			return false, err
		}
	}

	return true, nil
}

// InsertStatusHistoryTx inserts a row into transaction_status_history.
func (r *Repository) InsertStatusHistoryTx(ctx context.Context, tx *sql.Tx, h domain.StatusHistory) error {
	var fromStatus sql.NullString
	if h.FromStatus != "" {
		fromStatus = sql.NullString{String: h.FromStatus, Valid: true}
	}
	var eventID sql.NullString
	if h.EventID != "" {
		eventID = sql.NullString{String: h.EventID, Valid: true}
	}

	_, err := tx.ExecContext(ctx,
		`INSERT INTO transaction_status_history (transaction_id, from_status, to_status, source, event_id)
		 VALUES (?, ?, ?, ?, ?)`,
		h.TransactionID, fromStatus, string(h.ToStatus), string(h.Source), eventID,
	)
	if err != nil {
		return classifyConstraintError(err)
	}
	return nil
}

// InsertCallbackEventTx records an audit entry for a cryptographically valid callback.
func (r *Repository) InsertCallbackEventTx(ctx context.Context, tx *sql.Tx, ev domain.CallbackEvent) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO callback_events (event_id, transaction_id, status, amount, outcome)
		 VALUES (?, ?, ?, ?, ?)`,
		ev.EventID, ev.TransactionID, string(ev.Status), ev.Amount, string(ev.Outcome),
	)
	if err != nil {
		return fmt.Errorf("insert callback event: %w", err)
	}
	return nil
}

// InsertTransactionConflictTx records a conflicting final status for manual review.
func (r *Repository) InsertTransactionConflictTx(ctx context.Context, tx *sql.Tx, c domain.TransactionConflict) error {
	var eventID sql.NullString
	if c.EventID != "" {
		eventID = sql.NullString{String: c.EventID, Valid: true}
	}

	_, err := tx.ExecContext(ctx,
		`INSERT INTO transaction_conflicts (transaction_id, source, event_id, current_status, incoming_status, raw_payload)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		c.TransactionID, string(c.Source), eventID, string(c.CurrentStatus), string(c.IncomingStatus), c.RawPayload,
	)
	if err != nil {
		return fmt.Errorf("insert transaction conflict: %w", err)
	}
	return nil
}

// CountFinalTransitions returns the number of transitions to SUCCESS or FAILED for a transaction.
func (r *Repository) CountFinalTransitions(ctx context.Context, txID string) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM transaction_status_history
		 WHERE transaction_id = ? AND to_status IN ('SUCCESS', 'FAILED')`,
		txID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count final transitions: %w", err)
	}
	return count, nil
}

// CountTransactionsByBillID returns the total number of transactions stored for a bill.
func (r *Repository) CountTransactionsByBillID(ctx context.Context, billID string) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM transactions WHERE bill_id = ?`,
		billID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count transactions by bill: %w", err)
	}
	return count, nil
}

// CountAllTransactions returns the total number of transactions in the database.
func (r *Repository) CountAllTransactions(ctx context.Context) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM transactions`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count all transactions: %w", err)
	}
	return count, nil
}

// ListStatusHistory returns all status history rows for a transaction ordered chronologically.
func (r *Repository) ListStatusHistory(ctx context.Context, txID string) ([]domain.StatusHistory, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, transaction_id, from_status, to_status, source, event_id, created_at
		 FROM transaction_status_history
		 WHERE transaction_id = ?
		 ORDER BY id ASC`,
		txID,
	)
	if err != nil {
		return nil, fmt.Errorf("list status history: %w", err)
	}
	defer rows.Close()

	var result []domain.StatusHistory
	for rows.Next() {
		var h domain.StatusHistory
		var fromStatus, eventID sql.NullString
		var toStatus, source string
		if err := rows.Scan(&h.ID, &h.TransactionID, &fromStatus, &toStatus, &source, &eventID, &h.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan status history: %w", err)
		}
		h.FromStatus = fromStatus.String
		h.ToStatus = domain.TransactionStatus(toStatus)
		h.Source = domain.TransitionSource(source)
		h.EventID = eventID.String
		result = append(result, h)
	}
	return result, rows.Err()
}

// ListConflicts returns all recorded final-status conflicts for a transaction.
func (r *Repository) ListConflicts(ctx context.Context, txID string) ([]domain.TransactionConflict, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, transaction_id, source, event_id, current_status, incoming_status, raw_payload, created_at
		 FROM transaction_conflicts
		 WHERE transaction_id = ?
		 ORDER BY id ASC`,
		txID,
	)
	if err != nil {
		return nil, fmt.Errorf("list conflicts: %w", err)
	}
	defer rows.Close()

	var result []domain.TransactionConflict
	for rows.Next() {
		var c domain.TransactionConflict
		var eventID sql.NullString
		var source, currentStatus, incomingStatus string
		if err := rows.Scan(
			&c.ID, &c.TransactionID, &source, &eventID,
			&currentStatus, &incomingStatus, &c.RawPayload, &c.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan conflict: %w", err)
		}
		c.Source = domain.TransitionSource(source)
		c.EventID = eventID.String
		c.CurrentStatus = domain.TransactionStatus(currentStatus)
		c.IncomingStatus = domain.TransactionStatus(incomingStatus)
		result = append(result, c)
	}
	return result, rows.Err()
}

// ListCallbackEvents returns all recorded callback audit events for a transaction.
func (r *Repository) ListCallbackEvents(ctx context.Context, txID string) ([]domain.CallbackEvent, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, event_id, transaction_id, status, amount, outcome, received_at
		 FROM callback_events
		 WHERE transaction_id = ?
		 ORDER BY id ASC`,
		txID,
	)
	if err != nil {
		return nil, fmt.Errorf("list callback events: %w", err)
	}
	defer rows.Close()

	var result []domain.CallbackEvent
	for rows.Next() {
		var ev domain.CallbackEvent
		var status, outcome string
		if err := rows.Scan(&ev.ID, &ev.EventID, &ev.TransactionID, &status, &ev.Amount, &outcome, &ev.ReceivedAt); err != nil {
			return nil, fmt.Errorf("scan callback event: %w", err)
		}
		ev.Status = domain.TransactionStatus(status)
		ev.Outcome = domain.CallbackOutcome(outcome)
		result = append(result, ev)
	}
	return result, rows.Err()
}

func classifyConstraintError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") {
		switch {
		case strings.Contains(msg, "transactions.outlet_id, transactions.idempotency_key"):
			return fmt.Errorf("%w: %v", domain.ErrIdempotencyConflict, err)
		case strings.Contains(msg, "transactions.bill_id"):
			return fmt.Errorf("%w: %v", domain.ErrBillAlreadyHasTransaction, err)
		case strings.Contains(msg, "transaction_status_history.transaction_id"):
			return fmt.Errorf("%w: %v", domain.ErrDuplicateFinalTransition, err)
		}
	}
	return err
}

