package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bimasakti-payment-adapter/internal/config"
	"bimasakti-payment-adapter/internal/mockprincipal"
)

func main() {
	cfg := config.Load()
	defaultCallbackURL := cfg.CallbackBaseURL + "/callbacks/principal"

	svc := mockprincipal.New(cfg.HMACSecret, defaultCallbackURL)

	srv := &http.Server{
		Addr:              ":" + cfg.MockPrincipalPort,
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("mock-principal listening on :%s (default callback URL: %s)", cfg.MockPrincipalPort, defaultCallbackURL)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("mock-principal server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down mock-principal...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("mock-principal shutdown error: %v", err)
	}
}

