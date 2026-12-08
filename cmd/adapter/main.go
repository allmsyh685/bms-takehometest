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
	"bimasakti-payment-adapter/internal/handler"
	"bimasakti-payment-adapter/internal/principalclient"
	"bimasakti-payment-adapter/internal/repository"
	"bimasakti-payment-adapter/internal/service"
)

func main() {
	cfg := config.Load()

	db, err := repository.OpenSQLite(cfg.DBPath)
	if err != nil {
		log.Fatalf("open sqlite db: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			log.Printf("close db error: %v", closeErr)
		}
	}()

	repo := repository.New(db)
	initCtx, cancelInit := context.WithTimeout(context.Background(), 10*time.Second)
	if err := repo.Migrate(initCtx); err != nil {
		cancelInit()
		log.Fatalf("migrate db: %v", err)
	}
	if err := repo.Seed(initCtx); err != nil {
		cancelInit()
		log.Fatalf("seed db: %v", err)
	}
	cancelInit()

	pClient := principalclient.New(cfg.PrincipalBaseURL, cfg.PrincipalTimeout)
	paymentSvc := service.NewPaymentService(repo, pClient)
	callbackSvc := service.NewCallbackService(repo)
	callbackHandler := handler.NewCallbackHandler(callbackSvc, cfg.HMACSecret)

	router := handler.NewRouter(handler.RouterDeps{
		Auth:            repo,
		PaymentService:  paymentSvc,
		CallbackHandler: callbackHandler,
	})

	srv := &http.Server{
		Addr:              ":" + cfg.AdapterPort,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("adapter listening on :%s (db=%s, principal=%s, timeout=%s)",
			cfg.AdapterPort, cfg.DBPath, cfg.PrincipalBaseURL, cfg.PrincipalTimeout)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("adapter server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down adapter...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("adapter shutdown error: %v", err)
	}
}
