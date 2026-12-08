package handler

import (
	"net/http"

	"bimasakti-payment-adapter/internal/service"
)

// RouterDeps groups dependencies wired into the Adapter HTTP router.
type RouterDeps struct {
	Auth            OutletAuthenticator
	PaymentService  *service.PaymentService
	CallbackHandler http.Handler
}

// NewRouter builds the native net/http ServeMux for the Adapter (+ Callback) server.
func NewRouter(deps RouterDeps) http.Handler {
	mux := http.NewServeMux()

	if deps.PaymentService != nil && deps.Auth != nil {
		paymentHandler := NewPaymentHandler(deps.PaymentService)
		mux.Handle("POST /payments", BearerAuth(deps.Auth, http.HandlerFunc(paymentHandler.HandleCreatePayment)))
	}

	if deps.CallbackHandler != nil {
		mux.Handle("POST /callbacks/principal", deps.CallbackHandler)
	}

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	return mux
}

