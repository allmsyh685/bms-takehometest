package domain

type BillStatus string

const (
	BillStatusUnpaid BillStatus = "UNPAID"
	BillStatusPaid   BillStatus = "PAID"
)

type TransactionStatus string

const (
	StatusPending TransactionStatus = "PENDING"
	StatusSuccess TransactionStatus = "SUCCESS"
	StatusFailed  TransactionStatus = "FAILED"
)

// IsFinal reports whether the transaction status is terminal (SUCCESS or FAILED).
func (s TransactionStatus) IsFinal() bool {
	return s == StatusSuccess || s == StatusFailed
}

// IsValid reports whether s is one of the allowed transaction statuses.
func (s TransactionStatus) IsValid() bool {
	return s == StatusPending || s == StatusSuccess || s == StatusFailed
}

type DispatchStatus string

const (
	DispatchInit       DispatchStatus = "INIT"
	DispatchDispatched DispatchStatus = "DISPATCHED"
	DispatchTimedOut   DispatchStatus = "TIMED_OUT"
)

type TransitionSource string

const (
	SourceInit          TransitionSource = "INIT"
	SourcePrincipalSync TransitionSource = "PRINCIPAL_SYNC"
	SourceCallback      TransitionSource = "CALLBACK"
)

type CallbackOutcome string

const (
	CallbackOutcomeApplied          CallbackOutcome = "APPLIED"
	CallbackOutcomeDuplicateIgnored CallbackOutcome = "DUPLICATE_IGNORED"
	CallbackOutcomeConflictRecorded CallbackOutcome = "CONFLICT_RECORDED"
)

type Outlet struct {
	ID        string
	Name      string
	APIToken  string
	CreatedAt string
}

type Bill struct {
	ID        string
	OutletID  string
	Amount    int64
	Status    BillStatus
	CreatedAt string
	UpdatedAt string
}

type Transaction struct {
	ID             string
	OutletID       string
	BillID         string
	IdempotencyKey string
	Amount         int64
	Status         TransactionStatus
	DispatchStatus DispatchStatus
	CreatedAt      string
	UpdatedAt      string
}

type StatusHistory struct {
	ID            int64
	TransactionID string
	FromStatus    string
	ToStatus      TransactionStatus
	Source        TransitionSource
	EventID       string
	CreatedAt     string
}

type CallbackEvent struct {
	ID            int64
	EventID       string
	TransactionID string
	Status        TransactionStatus
	Amount        int64
	Outcome       CallbackOutcome
	ReceivedAt    string
}

type TransactionConflict struct {
	ID             int64
	TransactionID  string
	Source         TransitionSource
	EventID        string
	CurrentStatus  TransactionStatus
	IncomingStatus TransactionStatus
	RawPayload     string
	CreatedAt      string
}

