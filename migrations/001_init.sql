CREATE TABLE IF NOT EXISTS outlets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    api_token TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS bills (
    id TEXT PRIMARY KEY,
    outlet_id TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK (amount > 0),
    status TEXT NOT NULL DEFAULT 'UNPAID' CHECK (status IN ('UNPAID', 'PAID')),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    FOREIGN KEY (outlet_id) REFERENCES outlets(id)
);

CREATE TABLE IF NOT EXISTS transactions (
    id TEXT PRIMARY KEY,
    outlet_id TEXT NOT NULL,
    bill_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK (amount > 0),
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'SUCCESS', 'FAILED')),
    dispatch_status TEXT NOT NULL DEFAULT 'INIT' CHECK (dispatch_status IN ('INIT', 'DISPATCHED', 'TIMED_OUT')),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    FOREIGN KEY (outlet_id) REFERENCES outlets(id),
    FOREIGN KEY (bill_id) REFERENCES bills(id),
    UNIQUE (outlet_id, idempotency_key)
);

-- Guarantees a bill can have at most ONE accepted/active transaction, even across different Idempotency-Keys.
CREATE UNIQUE INDEX IF NOT EXISTS uq_transactions_active_bill
    ON transactions(bill_id)
    WHERE status IN ('PENDING', 'SUCCESS');

CREATE TABLE IF NOT EXISTS transaction_status_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    transaction_id TEXT NOT NULL,
    from_status TEXT,
    to_status TEXT NOT NULL CHECK (to_status IN ('PENDING', 'SUCCESS', 'FAILED')),
    source TEXT NOT NULL CHECK (source IN ('INIT', 'PRINCIPAL_SYNC', 'CALLBACK')),
    event_id TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    FOREIGN KEY (transaction_id) REFERENCES transactions(id)
);

-- Guarantees at most ONE transition to a final status per transaction at the database level.
CREATE UNIQUE INDEX IF NOT EXISTS uq_tx_single_final_transition
    ON transaction_status_history(transaction_id)
    WHERE to_status IN ('SUCCESS', 'FAILED');

CREATE TABLE IF NOT EXISTS callback_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL,
    transaction_id TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('SUCCESS', 'FAILED')),
    amount INTEGER NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('APPLIED', 'DUPLICATE_IGNORED', 'CONFLICT_RECORDED')),
    received_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    FOREIGN KEY (transaction_id) REFERENCES transactions(id)
);

CREATE TABLE IF NOT EXISTS transaction_conflicts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    transaction_id TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN ('PRINCIPAL_SYNC', 'CALLBACK')),
    event_id TEXT,
    current_status TEXT NOT NULL CHECK (current_status IN ('SUCCESS', 'FAILED')),
    incoming_status TEXT NOT NULL CHECK (incoming_status IN ('SUCCESS', 'FAILED')),
    raw_payload TEXT NOT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    FOREIGN KEY (transaction_id) REFERENCES transactions(id)
);

