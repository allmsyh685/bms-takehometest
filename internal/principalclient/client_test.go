package principalclient_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/principalclient"
)

func TestClient_Pay_DirectConflictAndTimeout(t *testing.T) {
	mockSvc := mockprincipal.New("test-secret", "")
	mockSrv := httptest.NewServer(mockSvc.Handler())
	t.Cleanup(mockSrv.Close)

	client := principalclient.New(mockSrv.URL, 150*time.Millisecond)
	ctx := context.Background()

	// 1. Direct PENDING response.
	resp, err := client.Pay(ctx, principalclient.PaymentRequest{
		Reference: "TRX-001",
		BillID:    "BILL-001",
		Amount:    60000,
	})
	if err != nil {
		t.Fatalf("Pay failed: %v", err)
	}
	if resp.Reference != "TRX-001" || resp.Status != domain.StatusPending || resp.Amount != 60000 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// 2. Conflict on same reference with different amount.
	_, err = client.Pay(ctx, principalclient.PaymentRequest{
		Reference: "TRX-001",
		BillID:    "BILL-001",
		Amount:    70000,
	})
	if !errors.Is(err, principalclient.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}

	// 3. Timeout after record, then retry returns SUCCESS.
	mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:                  mockprincipal.ModeTimeoutAfterRecord,
		TimeoutDelay:          400 * time.Millisecond,
		TimeoutRecordedStatus: domain.StatusSuccess,
	})

	_, err = client.Pay(ctx, principalclient.PaymentRequest{
		Reference: "TRX-TIMEOUT-1",
		BillID:    "BILL-002",
		Amount:    60000,
	})
	if !errors.Is(err, principalclient.ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}

	retryResp, err := client.Pay(ctx, principalclient.PaymentRequest{
		Reference: "TRX-TIMEOUT-1",
		BillID:    "BILL-002",
		Amount:    60000,
	})
	if err != nil {
		t.Fatalf("retry Pay failed: %v", err)
	}
	if retryResp.Status != domain.StatusSuccess {
		t.Fatalf("expected SUCCESS on retry, got %q", retryResp.Status)
	}
}

