package tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"bimasakti-payment-adapter/internal/crypto"
	"bimasakti-payment-adapter/internal/domain"
	"bimasakti-payment-adapter/internal/mockprincipal"
	"bimasakti-payment-adapter/internal/service"
)

// Scenario 1 — Idempotency key: duplicate dan conflict.
// Kirim dua payment request bersamaan untuk BILL-001 dengan key dan payload yang sama.
// Keduanya harus mengembalikan transactionId yang sama dan mock hanya memproses satu pembayaran.
// Pakai key tersebut untuk BILL-002 atau untuk BILL-001 dengan amount berbeda.
// Kedua variasi harus mengembalikan 409 Conflict tanpa transaksi baru.
func TestScenario1_IdempotencyKey_DuplicateAndConflict(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	const workers = 2
	codes := make([]int, workers)
	results := make([]service.PaymentResult, workers)
	errs := make([]error, workers)

	runConcurrently(workers, func(idx int) {
		code, res, _, err := env.postPayment(testOutletToken, "pay-001", "BILL-001", 60000)
		codes[idx], results[idx], errs[idx] = code, res, err
	})

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent request %d error: %v", i, errs[i])
		}
		if codes[i] != http.StatusOK {
			t.Fatalf("concurrent request %d expected 200, got %d", i, codes[i])
		}
	}

	if results[0].TransactionID == "" || results[0].TransactionID != results[1].TransactionID {
		t.Fatalf("expected identical transactionId across duplicate concurrent requests, got %q and %q",
			results[0].TransactionID, results[1].TransactionID)
	}
	txID := results[0].TransactionID

	// Variation 1: Reuse same key for BILL-002 -> 409 Conflict.
	codeDiffBill, _, bodyDiffBill, err := env.postPayment(testOutletToken, "pay-001", "BILL-002", 60000)
	if err != nil {
		t.Fatalf("different bill request failed: %v", err)
	}
	if codeDiffBill != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for BILL-002 with same key, got %d (body=%s)", codeDiffBill, bodyDiffBill)
	}

	// Variation 2: Reuse same key for BILL-001 with different amount -> 409 Conflict.
	codeDiffAmt, _, bodyDiffAmt, err := env.postPayment(testOutletToken, "pay-001", "BILL-001", 70000)
	if err != nil {
		t.Fatalf("different amount request failed: %v", err)
	}
	if codeDiffAmt != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for different amount with same key, got %d (body=%s)", codeDiffAmt, bodyDiffAmt)
	}

	// Verify DB transaction count, status, final transitions, and mock processed count.
	totalTx, err := env.repo.CountAllTransactions(context.Background())
	if err != nil || totalTx != 1 {
		t.Fatalf("expected total DB transactions=1, got %d (err=%v)", totalTx, err)
	}
	env.assertMetrics(txID, domain.StatusPending, 0, 1)
}

// Scenario 2 — Tagihan sama, key berbeda.
// Kirim dua payment request untuk BILL-001 secara bersamaan dengan key berbeda.
// Hanya satu transaksi diterima dan satu pembayaran diproses di mock.
func TestScenario2_SameBill_DifferentKeys_Concurrent(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	keys := []string{"pay-bill1-a", "pay-bill1-b"}
	codes := make([]int, len(keys))
	results := make([]service.PaymentResult, len(keys))
	errs := make([]error, len(keys))

	runConcurrently(len(keys), func(idx int) {
		code, res, _, err := env.postPayment(testOutletToken, keys[idx], "BILL-001", 60000)
		codes[idx], results[idx], errs[idx] = code, res, err
	})

	var acceptedID string
	var acceptedCount, conflictCount int
	for i := range keys {
		if errs[i] != nil {
			t.Fatalf("request %d error: %v", i, errs[i])
		}
		switch codes[i] {
		case http.StatusOK:
			acceptedCount++
			acceptedID = results[i].TransactionID
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("request %d unexpected HTTP status %d", i, codes[i])
		}
	}

	if acceptedCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly 1 accepted (200) and 1 rejected (409), got accepted=%d conflict=%d",
			acceptedCount, conflictCount)
	}

	totalForBill, err := env.repo.CountTransactionsByBillID(context.Background(), "BILL-001")
	if err != nil || totalForBill != 1 {
		t.Fatalf("expected 1 DB transaction for BILL-001, got %d (err=%v)", totalForBill, err)
	}
	env.assertMetrics(acceptedID, domain.StatusPending, 0, 1)
}

// Scenario 3 — Timeout setelah pembayaran diproses.
// Mock mencatat pembayaran sebelum Adapter mengalami timeout. Status tetap PENDING.
// Lakukan retry dengan reference awal; mock mengembalikan SUCCESS untuk pembayaran yang sudah tercatat.
// Adapter menyimpan SUCCESS dan jumlah pembayaran di mock tetap satu.
func TestScenario3_TimeoutAfterRecorded_RetrySameReference(t *testing.T) {
	env := newScenarioEnv(t, 100*time.Millisecond)
	env.mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:                  mockprincipal.ModeTimeoutAfterRecord,
		TimeoutDelay:          450 * time.Millisecond,
		TimeoutRecordedStatus: domain.StatusSuccess,
	})

	// 1. Initial attempt times out after Mock Principal records the payment.
	code1, res1, body1, err := env.postPayment(testOutletToken, "pay-timeout-001", "BILL-001", 60000)
	if err != nil {
		t.Fatalf("initial payment HTTP call failed: %v", err)
	}
	if code1 != http.StatusOK || res1.Status != domain.StatusPending || res1.TransactionID == "" {
		t.Fatalf("expected 200 PENDING after timeout, got code=%d res=%+v body=%s", code1, res1, body1)
	}
	env.assertMetrics(res1.TransactionID, domain.StatusPending, 0, 1)

	// 2. Retry with same Idempotency-Key reuses the original reference and transitions to SUCCESS.
	code2, res2, body2, err := env.postPayment(testOutletToken, "pay-timeout-001", "BILL-001", 60000)
	if err != nil {
		t.Fatalf("retry payment HTTP call failed: %v", err)
	}
	if code2 != http.StatusOK || res2.Status != domain.StatusSuccess {
		t.Fatalf("expected 200 SUCCESS on retry, got code=%d res=%+v body=%s", code2, res2, body2)
	}
	if res2.TransactionID != res1.TransactionID {
		t.Fatalf("retry must preserve original reference %q, got %q", res1.TransactionID, res2.TransactionID)
	}

	env.assertMetrics(res1.TransactionID, domain.StatusSuccess, 1, 1)

	bill, err := env.repo.GetBillByID(context.Background(), "BILL-001")
	if err != nil || bill.Status != domain.BillStatusPaid {
		t.Fatalf("expected BILL-001 marked PAID, got %+v (err=%v)", bill, err)
	}
}

// Scenario 4 — Concurrent callbacks.
// Kirim dua callback FAILED yang valid secara bersamaan untuk transaksi PENDING, masing-masing dengan eventId berbeda.
// Status akhir harus FAILED dengan tepat satu transisi status.
// Duplicate callback berikutnya tetap menerima 2xx tanpa perubahan baru.
func TestScenario4_ConcurrentCallbacks_SameFinalStatus(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	code, payRes, body, err := env.postPayment(testOutletToken, "pay-cb-conc", "BILL-001", 60000)
	if err != nil || code != http.StatusOK || payRes.Status != domain.StatusPending {
		t.Fatalf("setup payment failed: code=%d res=%+v body=%s err=%v", code, payRes, body, err)
	}
	txID := payRes.TransactionID

	eventIDs := []string{"EVT-001", "EVT-002"}
	cbCodes := make([]int, len(eventIDs))
	cbResults := make([]service.CallbackResult, len(eventIDs))
	cbErrs := make([]error, len(eventIDs))

	runConcurrently(len(eventIDs), func(idx int) {
		c, r, _, e := env.sendSignedCallback(mockprincipal.CallbackPayload{
			EventID:   eventIDs[idx],
			Reference: txID,
			Status:    domain.StatusFailed,
			Amount:    60000,
		})
		cbCodes[idx], cbResults[idx], cbErrs[idx] = c, r, e
	})

	var appliedCount, dupCount int
	for i := range eventIDs {
		if cbErrs[i] != nil {
			t.Fatalf("concurrent callback %s error: %v", eventIDs[i], cbErrs[i])
		}
		if cbCodes[i] < 200 || cbCodes[i] >= 300 {
			t.Fatalf("concurrent callback %s expected 2xx, got %d", eventIDs[i], cbCodes[i])
		}
		switch cbResults[i].Outcome {
		case domain.CallbackOutcomeApplied:
			appliedCount++
		case domain.CallbackOutcomeDuplicateIgnored:
			dupCount++
		}
	}
	if appliedCount != 1 || dupCount != 1 {
		t.Fatalf("expected 1 APPLIED and 1 DUPLICATE_IGNORED, got applied=%d dup=%d", appliedCount, dupCount)
	}

	env.assertMetrics(txID, domain.StatusFailed, 1, 1)

	// Subsequent duplicate valid callback must still return 2xx with zero new transitions.
	dupCode, dupRes, dupBody, err := env.sendSignedCallback(mockprincipal.CallbackPayload{
		EventID:   "EVT-003",
		Reference: txID,
		Status:    domain.StatusFailed,
		Amount:    60000,
	})
	if err != nil {
		t.Fatalf("subsequent duplicate callback error: %v", err)
	}
	if dupCode < 200 || dupCode >= 300 {
		t.Fatalf("subsequent duplicate callback expected 2xx, got %d (body=%s)", dupCode, dupBody)
	}
	if dupRes.Outcome != domain.CallbackOutcomeDuplicateIgnored {
		t.Fatalf("expected DUPLICATE_IGNORED outcome, got %+v", dupRes)
	}

	env.assertMetrics(txID, domain.StatusFailed, 1, 1)
}

// Scenario 5 — Callback tiba sebelum HTTP response.
// Tahan response PENDING dari mock dan kirim callback SUCCESS lebih dulu.
// Setelah callback diproses, transaksi harus tetap SUCCESS meski response PENDING tiba belakangan.
func TestScenario5_CallbackArrivesBeforeHTTPResponse(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	recordedCh := make(chan string, 1)
	releaseCh := make(chan struct{})
	env.mockSvc.SetBehavior(mockprincipal.BehaviorConfig{
		Mode:       mockprincipal.ModeHoldResponse,
		RecordedCh: recordedCh,
		ReleaseCh:  releaseCh,
	})

	type payCallOutcome struct {
		code int
		res  service.PaymentResult
		body string
		err  error
	}
	payDone := make(chan payCallOutcome, 1)

	go func() {
		code, res, body, err := env.postPayment(testOutletToken, "pay-early-cb", "BILL-001", 60000)
		payDone <- payCallOutcome{code: code, res: res, body: body, err: err}
	}()

	// Wait deterministically until Mock Principal records the payment while holding PENDING HTTP response.
	var txID string
	select {
	case txID = <-recordedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for payment to reach Mock Principal")
	}

	// Send signed SUCCESS callback BEFORE the held PENDING HTTP response is released.
	cbCode, cbRes, cbBody, err := env.sendSignedCallback(mockprincipal.CallbackPayload{
		EventID:   "EVT-EARLY-SUCCESS",
		Reference: txID,
		Status:    domain.StatusSuccess,
		Amount:    60000,
	})
	if err != nil || cbCode != http.StatusOK || cbRes.Status != domain.StatusSuccess {
		t.Fatalf("early SUCCESS callback failed: code=%d res=%+v body=%s err=%v", cbCode, cbRes, cbBody, err)
	}

	// Release the held PENDING HTTP response from Mock Principal.
	close(releaseCh)

	select {
	case out := <-payDone:
		if out.err != nil {
			t.Fatalf("payment HTTP call failed: %v", out.err)
		}
		if out.code != http.StatusOK || out.res.TransactionID != txID {
			t.Fatalf("unexpected payment HTTP response: code=%d res=%+v body=%s", out.code, out.res, out.body)
		}
		if out.res.Status != domain.StatusSuccess {
			t.Fatalf("expected payment response to preserve SUCCESS, got %q", out.res.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for released payment HTTP response")
	}

	// Final DB state must remain SUCCESS with exactly 1 final transition and 1 mock payment.
	env.assertMetrics(txID, domain.StatusSuccess, 1, 1)
}

// Scenario 6 — Invalid atau conflicting callback.
// Untuk transaksi PENDING, test signature salah, reference yang tidak dikenal, dan amount yang berbeda secara terpisah.
// Ketiganya harus ditolak tanpa perubahan status.
// Setelah transaksi SUCCESS, kirim callback FAILED yang valid. Status tetap SUCCESS dan konflik tercatat.
func TestScenario6_InvalidAndConflictingCallbacks(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	code, payRes, body, err := env.postPayment(testOutletToken, "pay-cb-invalid", "BILL-001", 60000)
	if err != nil || code != http.StatusOK || payRes.Status != domain.StatusPending {
		t.Fatalf("setup payment failed: code=%d res=%+v body=%s err=%v", code, payRes, body, err)
	}
	txID := payRes.TransactionID

	// 1. Wrong signature -> rejected (401), status remains PENDING.
	badSigBody := fmt.Sprintf(`{"eventId":"EVT-BAD-SIG","reference":%q,"status":"FAILED","amount":60000}`, txID)
	badSigCode, _, err := env.sendRawCallback(badSigBody, "0000000000000000000000000000000000000000000000000000000000000000")
	if err != nil || badSigCode != http.StatusUnauthorized {
		t.Fatalf("wrong signature expected 401, got code=%d err=%v", badSigCode, err)
	}
	env.assertMetrics(txID, domain.StatusPending, 0, 1)

	// 2. Unknown reference (valid signature) -> rejected (404), status remains PENDING.
	unknownRefBody := `{"eventId":"EVT-UNKNOWN-REF","reference":"TRX-UNKNOWN-999","status":"FAILED","amount":60000}`
	unknownRefSig := crypto.SignHex([]byte(unknownRefBody), testHMACSecret)
	unknownRefCode, _, err := env.sendRawCallback(unknownRefBody, unknownRefSig)
	if err != nil || unknownRefCode != http.StatusNotFound {
		t.Fatalf("unknown reference expected 404, got code=%d err=%v", unknownRefCode, err)
	}
	env.assertMetrics(txID, domain.StatusPending, 0, 1)

	// 3. Mismatched amount (valid signature) -> rejected (400), status remains PENDING.
	wrongAmtBody := fmt.Sprintf(`{"eventId":"EVT-WRONG-AMT","reference":%q,"status":"FAILED","amount":50000}`, txID)
	wrongAmtSig := crypto.SignHex([]byte(wrongAmtBody), testHMACSecret)
	wrongAmtCode, _, err := env.sendRawCallback(wrongAmtBody, wrongAmtSig)
	if err != nil || wrongAmtCode != http.StatusBadRequest {
		t.Fatalf("mismatched amount expected 400, got code=%d err=%v", wrongAmtCode, err)
	}
	env.assertMetrics(txID, domain.StatusPending, 0, 1)

	// 4. Valid SUCCESS callback transitions transaction to SUCCESS.
	okCode, okRes, okBody, err := env.sendSignedCallback(mockprincipal.CallbackPayload{
		EventID:   "EVT-VALID-SUCCESS",
		Reference: txID,
		Status:    domain.StatusSuccess,
		Amount:    60000,
	})
	if err != nil || okCode != http.StatusOK || okRes.Status != domain.StatusSuccess {
		t.Fatalf("valid SUCCESS callback failed: code=%d res=%+v body=%s err=%v", okCode, okRes, okBody, err)
	}
	env.assertMetrics(txID, domain.StatusSuccess, 1, 1)

	// 5. Valid conflicting FAILED callback after SUCCESS -> status stays SUCCESS and conflict is recorded.
	conflictCode, conflictRes, conflictBody, err := env.sendSignedCallback(mockprincipal.CallbackPayload{
		EventID:   "EVT-CONFLICT-FAILED",
		Reference: txID,
		Status:    domain.StatusFailed,
		Amount:    60000,
	})
	if err != nil {
		t.Fatalf("conflicting FAILED callback HTTP error: %v", err)
	}
	if conflictCode < 200 || conflictCode >= 300 || !conflictRes.ConflictRecorded || conflictRes.Status != domain.StatusSuccess {
		t.Fatalf("unexpected conflicting callback response: code=%d res=%+v body=%s", conflictCode, conflictRes, conflictBody)
	}

	env.assertMetrics(txID, domain.StatusSuccess, 1, 1)

	conflicts, err := env.repo.ListConflicts(context.Background(), txID)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 conflict recorded for %s, got %d (err=%v)", txID, len(conflicts), err)
	}
	if conflicts[0].CurrentStatus != domain.StatusSuccess ||
		conflicts[0].IncomingStatus != domain.StatusFailed ||
		conflicts[0].EventID != "EVT-CONFLICT-FAILED" {
		t.Fatalf("unexpected conflict record: %+v", conflicts[0])
	}
}

// Scenario 7 — Invalid amount atau token.
// Tolak amount nol, negatif, atau berbeda dari data tagihan.
// Tolak juga payment request dengan token yang tidak valid.
// Tidak ada request yang diteruskan ke Principal.
func TestScenario7_InvalidAmountOrToken(t *testing.T) {
	env := newScenarioEnv(t, 2*time.Second)

	cases := []struct {
		name       string
		token      string
		idemKey    string
		billID     string
		amount     int64
		wantStatus int
	}{
		{"zero amount", testOutletToken, "pay-inv-zero", "BILL-001", 0, http.StatusBadRequest},
		{"negative amount", testOutletToken, "pay-inv-neg", "BILL-001", -60000, http.StatusBadRequest},
		{"mismatched bill amount", testOutletToken, "pay-inv-mismatch", "BILL-001", 50000, http.StatusUnprocessableEntity},
		{"invalid token", "invalid-token-999", "pay-inv-token", "BILL-001", 60000, http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, body, err := env.postPayment(tc.token, tc.idemKey, tc.billID, tc.amount)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if code != tc.wantStatus {
				t.Fatalf("expected status %d, got %d (body=%s)", tc.wantStatus, code, body)
			}
		})
	}

	totalTx, err := env.repo.CountAllTransactions(context.Background())
	if err != nil || totalTx != 0 {
		t.Fatalf("expected 0 DB transactions created, got %d (err=%v)", totalTx, err)
	}
	if got := env.mockSvc.ProcessedCount(); got != 0 {
		t.Fatalf("expected 0 processed payments in Mock Principal, got %d", got)
	}
	if got := env.mockSvc.RequestsReceived(); got != 0 {
		t.Fatalf("expected 0 HTTP requests forwarded to Mock Principal, got %d", got)
	}
}

