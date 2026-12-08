package mockprincipal

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"bimasakti-payment-adapter/internal/domain"
)

type paymentRequest struct {
	Reference string `json:"reference"`
	BillID    string `json:"billId"`
	Amount    int64  `json:"amount"`
}

type paymentResponse struct {
	Reference string                   `json:"reference"`
	Status    domain.TransactionStatus `json:"status"`
	Amount    int64                    `json:"amount"`
}

type behaviorRequest struct {
	Mode                  BehaviorMode             `json:"mode"`
	DirectStatus          domain.TransactionStatus `json:"directStatus"`
	TimeoutDelayMs        int                      `json:"timeoutDelayMs"`
	TimeoutRecordedStatus domain.TransactionStatus `json:"timeoutRecordedStatus"`
}

type sendCallbackRequest struct {
	CallbackURL string                   `json:"callbackUrl"`
	EventID     string                   `json:"eventId"`
	Reference   string                   `json:"reference"`
	Status      domain.TransactionStatus `json:"status"`
	Amount      int64                    `json:"amount"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// Handler returns the HTTP router exposing the Mock Principal API and local inspection routes.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /principal/payments", s.handlePayment)
	mux.HandleFunc("GET /principal/stats", s.handleStats)
	mux.HandleFunc("POST /principal/admin/behavior", s.handleSetBehavior)
	mux.HandleFunc("POST /principal/admin/send-callback", s.handleSendCallback)
	mux.HandleFunc("POST /principal/admin/reset", s.handleReset)
	mux.HandleFunc("GET /health", s.handleHealth)
	return mux
}

func (s *Service) handlePayment(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requestsReceived++
	s.mu.Unlock()

	var req paymentRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid request payload"})
		return
	}

	req.Reference = strings.TrimSpace(req.Reference)
	req.BillID = strings.TrimSpace(req.BillID)
	if req.Reference == "" || req.BillID == "" || req.Amount <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "reference, billId, and positive integer amount are required"})
		return
	}

	s.mu.Lock()
	if existing, ok := s.records[req.Reference]; ok {
		s.mu.Unlock()
		if existing.BillID != req.BillID || existing.Amount != req.Amount {
			writeJSON(w, http.StatusConflict, errorResponse{Error: "reference already exists with different payload"})
			return
		}
		writeJSON(w, http.StatusOK, paymentResponse{
			Reference: existing.Reference,
			Status:    existing.Status,
			Amount:    existing.Amount,
		})
		return
	}

	// Record new payment under lock before releasing for any simulated delay/hold.
	behavior := s.behavior
	status := behavior.DirectStatus
	if behavior.Mode == ModeTimeoutAfterRecord {
		status = behavior.TimeoutRecordedStatus
	} else if behavior.Mode == ModeHoldResponse {
		status = domain.StatusPending
	}
	if !status.IsValid() {
		status = domain.StatusPending
	}

	rec := PaymentRecord{
		Reference: req.Reference,
		BillID:    req.BillID,
		Amount:    req.Amount,
		Status:    status,
		CreatedAt: time.Now().UTC(),
	}
	s.records[req.Reference] = rec
	s.processedCount++
	s.mu.Unlock()

	// Execute deterministic fault injection outside the mutex.
	switch behavior.Mode {
	case ModeTimeoutAfterRecord:
		timer := time.NewTimer(behavior.TimeoutDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	case ModeHoldResponse:
		if behavior.RecordedCh != nil {
			select {
			case behavior.RecordedCh <- rec.Reference:
			case <-r.Context().Done():
				return
			}
		}
		if behavior.ReleaseCh != nil {
			select {
			case <-behavior.ReleaseCh:
			case <-r.Context().Done():
				return
			}
		}
	}

	writeJSON(w, http.StatusOK, paymentResponse{
		Reference: rec.Reference,
		Status:    rec.Status,
		Amount:    rec.Amount,
	})
}

func (s *Service) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Stats())
}

func (s *Service) handleSetBehavior(w http.ResponseWriter, r *http.Request) {
	var req behaviorRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid behavior payload"})
		return
	}

	switch req.Mode {
	case "", ModeDirect, ModeTimeoutAfterRecord, ModeHoldResponse:
	default:
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "unsupported mode"})
		return
	}
	if req.DirectStatus != "" && !req.DirectStatus.IsValid() {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid directStatus"})
		return
	}
	if req.TimeoutRecordedStatus != "" && !req.TimeoutRecordedStatus.IsValid() {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid timeoutRecordedStatus"})
		return
	}

	s.SetBehavior(BehaviorConfig{
		Mode:                  req.Mode,
		DirectStatus:          req.DirectStatus,
		TimeoutDelay:          time.Duration(req.TimeoutDelayMs) * time.Millisecond,
		TimeoutRecordedStatus: req.TimeoutRecordedStatus,
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *Service) handleSendCallback(w http.ResponseWriter, r *http.Request) {
	var req sendCallbackRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid callback request payload"})
		return
	}
	if strings.TrimSpace(req.EventID) == "" || strings.TrimSpace(req.Reference) == "" || req.Amount <= 0 || !req.Status.IsFinal() {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "eventId, reference, final status, and positive amount are required"})
		return
	}

	code, body, err := s.SendCallback(r.Context(), req.CallbackURL, CallbackPayload{
		EventID:   req.EventID,
		Reference: req.Reference,
		Status:    req.Status,
		Amount:    req.Amount,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"callbackStatusCode": code,
		"callbackResponse":   string(body),
	})
}

func (s *Service) handleReset(w http.ResponseWriter, _ *http.Request) {
	s.Reset()
	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

func (s *Service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func decodeStrictJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

