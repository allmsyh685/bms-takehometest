package mockprincipal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/crypto"
	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/mockprincipal"
)

type paymentResp struct {
	Reference string                   `json:"reference"`
	Status    domain.TransactionStatus `json:"status"`
	Amount    int64                    `json:"amount"`
}

func postJSON(t *testing.T, client *http.Client, url, body string) (*http.Response, []byte, error) {
	t.Helper()
	resp, err := client.Post(url, "application/json", bytes.NewBufferString(body))
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(resp.Body)
	return resp, data, readErr
}

func TestPrincipalPayments_IdempotentAndConcurrent(t *testing.T) {
	svc := mockprincipal.New("test-secret", "")
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, workers)
	resps := make([]paymentResp, workers)
	errs := make([]error, workers)

	payload := `{"reference":"TRX-001","billId":"BILL-001","amount":60000}`
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			resp, body, err := postJSON(t, srv.Client(), srv.URL+"/principal/payments", payload)
			if err != nil {
				errs[idx] = err
				return
			}
			codes[idx] = resp.StatusCode
			if err := json.Unmarshal(body, &resps[idx]); err != nil {
				errs[idx] = err
			}
		}(i)
	}

	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if codes[i] != http.StatusOK {
			t.Fatalf("worker %d expected 200, got %d", i, codes[i])
		}
		if resps[i].Reference != "TRX-001" || resps[i].Status != domain.StatusPending || resps[i].Amount != 60000 {
			t.Fatalf("worker %d unexpected response: %+v", i, resps[i])
		}
	}

	if got := svc.ProcessedCount(); got != 1 {
		t.Fatalf("expected ProcessedCount=1, got %d", got)
	}
	if got := svc.RequestsReceived(); got != workers {
		t.Fatalf("expected RequestsReceived=%d, got %d", workers, got)
	}
}

func TestPrincipalPayments_PayloadConflict(t *testing.T) {
	svc := mockprincipal.New("test-secret", "")
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	resp, _, err := postJSON(t, srv.Client(), srv.URL+"/principal/payments",
		`{"reference":"TRX-001","billId":"BILL-001","amount":60000}`)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("initial payment failed: status=%v err=%v", resp, err)
	}

	// Same reference, different amount -> 409 Conflict.
	resp, _, err = postJSON(t, srv.Client(), srv.URL+"/principal/payments",
		`{"reference":"TRX-001","billId":"BILL-001","amount":70000}`)
	if err != nil {
		t.Fatalf("conflict amount request failed: %v", err)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for different amount, got %d", resp.StatusCode)
	}

	// Same reference, different billId -> 409 Conflict.
	resp, _, err = postJSON(t, srv.Client(), srv.URL+"/principal/payments",
		`{"reference":"TRX-001","billId":"BILL-002","amount":60000}`)
	if err != nil {
		t.Fatalf("conflict billId request failed: %v", err)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for different billId, got %d", resp.StatusCode)
	}

	if got := svc.ProcessedCount(); got != 1 {
		t.Fatalf("expected ProcessedCount=1 after conflicts, got %d", got)
	}
}

func TestPrincipalPayments_InvalidInputs(t *testing.T) {
	svc := mockprincipal.New("test-secret", "")
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	badPayloads := []string{
		`{"reference":"","billId":"BILL-001","amount":60000}`,
		`{"reference":"TRX-1","billId":"","amount":60000}`,
		`{"reference":"TRX-1","billId":"BILL-001","amount":0}`,
		`{"reference":"TRX-1","billId":"BILL-001","amount":-500}`,
		`{"reference":"TRX-1","billId":"BILL-001","amount":60000.5}`,
		`not-json`,
	}

	for _, payload := range badPayloads {
		resp, _, err := postJSON(t, srv.Client(), srv.URL+"/principal/payments", payload)
		if err != nil {
			t.Fatalf("request %s error: %v", payload, err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %s expected 400, got %d", payload, resp.StatusCode)
		}
	}

	if got := svc.ProcessedCount(); got != 0 {
		t.Fatalf("expected ProcessedCount=0 for invalid inputs, got %d", got)
	}
}

func TestPrincipalPayments_TimeoutAfterRecordAndRetry(t *testing.T) {
	svc := mockprincipal.New("test-secret", "")
	svc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:                  mockprincipal.ModeTimeoutAfterRecord,
		TimeoutDelay:          500 * time.Millisecond,
		TimeoutRecordedStatus: domain.StatusSuccess,
	})
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	shortClient := &http.Client{Timeout: 80 * time.Millisecond}
	payload := `{"reference":"TRX-TIMEOUT-1","billId":"BILL-001","amount":60000}`

	// First attempt times out after Mock Principal has already recorded the payment.
	_, _, err := postJSON(t, shortClient, srv.URL+"/principal/payments", payload)
	if err == nil {
		t.Fatalf("expected client timeout error on first attempt, got nil")
	}

	if got := svc.ProcessedCount(); got != 1 {
		t.Fatalf("expected ProcessedCount=1 after recorded timeout, got %d", got)
	}

	// Retry with same reference returns recorded SUCCESS immediately without incrementing processedCount.
	resp, body, err := postJSON(t, shortClient, srv.URL+"/principal/payments", payload)
	if err != nil {
		t.Fatalf("retry should succeed without timing out: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on retry, got %d", resp.StatusCode)
	}

	var parsed paymentResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal retry response: %v", err)
	}
	if parsed.Status != domain.StatusSuccess || parsed.Reference != "TRX-TIMEOUT-1" {
		t.Fatalf("unexpected retry response: %+v", parsed)
	}
	if got := svc.ProcessedCount(); got != 1 {
		t.Fatalf("expected ProcessedCount to remain 1 after retry, got %d", got)
	}
}

func TestPrincipalPayments_HoldResponseMode(t *testing.T) {
	recordedCh := make(chan string, 1)
	releaseCh := make(chan struct{})

	svc := mockprincipal.New("test-secret", "")
	svc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:       mockprincipal.ModeHoldResponse,
		RecordedCh: recordedCh,
		ReleaseCh:  releaseCh,
	})
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	done := make(chan paymentResp, 1)
	errCh := make(chan error, 1)

	go func() {
		resp, body, err := postJSON(t, srv.Client(), srv.URL+"/principal/payments",
			`{"reference":"TRX-HOLD-1","billId":"BILL-001","amount":60000}`)
		if err != nil {
			errCh <- err
			return
		}
		if resp.StatusCode != http.StatusOK {
			errCh <- io.ErrUnexpectedEOF
			return
		}
		var pr paymentResp
		if err := json.Unmarshal(body, &pr); err != nil {
			errCh <- err
			return
		}
		done <- pr
	}()

	// Wait deterministically until Mock Principal records the payment.
	select {
	case ref := <-recordedCh:
		if ref != "TRX-HOLD-1" {
			t.Fatalf("expected recorded ref TRX-HOLD-1, got %q", ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for payment to be recorded")
	}

	// Response must still be held before releaseCh is closed.
	select {
	case pr := <-done:
		t.Fatalf("response returned early before release: %+v", pr)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseCh)

	select {
	case err := <-errCh:
		t.Fatalf("held request failed: %v", err)
	case pr := <-done:
		if pr.Status != domain.StatusPending || pr.Reference != "TRX-HOLD-1" {
			t.Fatalf("unexpected released response: %+v", pr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for released response")
	}

	if got := svc.ProcessedCount(); got != 1 {
		t.Fatalf("expected ProcessedCount=1, got %d", got)
	}
}

func TestPrincipal_SendCallbackAndResend_SignedHMAC(t *testing.T) {
	const secret = "callback-hmac-secret"
	var receivedCount atomic.Int32

	callbackReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		sig := r.Header.Get("X-Signature")
		if !crypto.VerifyHex(rawBody, secret, sig) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		receivedCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(callbackReceiver.Close)

	svc := mockprincipal.New(secret, callbackReceiver.URL)
	ctx := context.Background()

	for _, eventID := range []string{"EVT-001", "EVT-002"} {
		code, _, err := svc.SendCallback(ctx, "", mockprincipal.CallbackPayload{
			EventID:   eventID,
			Reference: "TRX-001",
			Status:    domain.StatusFailed,
			Amount:    60000,
		})
		if err != nil {
			t.Fatalf("SendCallback(%s) failed: %v", eventID, err)
		}
		if code != http.StatusOK {
			t.Fatalf("SendCallback(%s) expected 200, got %d", eventID, code)
		}
	}

	if got := receivedCount.Load(); got != 2 {
		t.Fatalf("expected 2 valid signed callbacks received, got %d", got)
	}
}

func TestPrincipal_StatsAndAdminEndpoints(t *testing.T) {
	svc := mockprincipal.New("test-secret", "")
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	// Switch behavior to DIRECT SUCCESS via admin endpoint.
	resp, _, err := postJSON(t, srv.Client(), srv.URL+"/principal/admin/behavior",
		`{"mode":"DIRECT","directStatus":"SUCCESS"}`)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("admin behavior update failed: resp=%v err=%v", resp, err)
	}

	resp, body, err := postJSON(t, srv.Client(), srv.URL+"/principal/payments",
		`{"reference":"TRX-ADMIN-1","billId":"BILL-001","amount":60000}`)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("payment failed: resp=%v err=%v", resp, err)
	}
	var pr paymentResp
	if err := json.Unmarshal(body, &pr); err != nil {
		t.Fatalf("unmarshal paymentResp: %v", err)
	}
	if pr.Status != domain.StatusSuccess {
		t.Fatalf("expected DIRECT SUCCESS, got %q", pr.Status)
	}

	// Verify GET /principal/stats.
	statsResp, err := srv.Client().Get(srv.URL + "/principal/stats")
	if err != nil {
		t.Fatalf("GET /principal/stats failed: %v", err)
	}
	defer statsResp.Body.Close()
	var stats mockprincipal.Stats
	if err := json.NewDecoder(statsResp.Body).Decode(&stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.ProcessedCount != 1 || stats.RequestsReceived != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Reset and verify counts return to 0.
	resp, _, err = postJSON(t, srv.Client(), srv.URL+"/principal/admin/reset", `{}`)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("reset failed: resp=%v err=%v", resp, err)
	}
	if svc.ProcessedCount() != 0 || svc.RequestsReceived() != 0 {
		t.Fatalf("expected counts reset to 0, got processed=%d requests=%d", svc.ProcessedCount(), svc.RequestsReceived())
	}
}

