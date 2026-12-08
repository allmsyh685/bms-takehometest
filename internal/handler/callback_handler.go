package handler

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"bimasakti-payment-adapter/internal/crypto"
	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/service"
)

type principalCallbackRequest struct {
	EventID   string                   `json:"eventId"`
	Reference string                   `json:"reference"`
	Status    domain.TransactionStatus `json:"status"`
	Amount    int64                    `json:"amount"`
}

// CallbackHandler verifies X-Signature over raw HTTP body bytes and delegates
// callback processing to CallbackService.
type CallbackHandler struct {
	callbackSvc *service.CallbackService
	hmacSecret  string
}

// NewCallbackHandler constructs a CallbackHandler.
func NewCallbackHandler(callbackSvc *service.CallbackService, hmacSecret string) *CallbackHandler {
	return &CallbackHandler{
		callbackSvc: callbackSvc,
		hmacSecret:  hmacSecret,
	}
}

// ServeHTTP handles POST /callbacks/principal.
func (h *CallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "failed to read request body"})
		return
	}

	signature := r.Header.Get("X-Signature")
	if !crypto.VerifyHex(rawBody, h.hmacSecret, signature) {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Error: "invalid signature"})
		return
	}

	var req principalCallbackRequest
	if err := decodeStrictJSON(bytes.NewReader(rawBody), &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid callback JSON payload"})
		return
	}

	res, err := h.callbackSvc.HandleCallback(r.Context(), service.CallbackInput{
		EventID:    req.EventID,
		Reference:  req.Reference,
		Status:     req.Status,
		Amount:     req.Amount,
		RawPayload: string(rawBody),
	})
	if err != nil {
		writeCallbackError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func writeCallbackError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidInput), errors.Is(err, domain.ErrAmountMismatch):
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
	case errors.Is(err, domain.ErrTransactionNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{Error: err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
	}
}

