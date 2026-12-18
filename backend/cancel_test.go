package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type cancelStateProvider struct {
	*fakeProvider
	state     string
	cancelErr error
}

func (p *cancelStateProvider) Get(_ context.Context, reservationType, id string) (Reservation, []SMS, error) {
	if isRental(reservationType) {
		return p.fakeProvider.Get(context.Background(), reservationType, id)
	}
	state := p.state
	if state == "" {
		state = "verificationPending"
	}
	return Reservation{ID: id, Number: "15555550100", State: state}, p.sms, nil
}

func (p *cancelStateProvider) Cancel(ctx context.Context, id string) error {
	if p.cancelErr != nil {
		return p.cancelErr
	}
	return p.fakeProvider.Cancel(ctx, id)
}

func TestCancelEnforcesMaxRetriesAndIdempotency(t *testing.T) {
	t.Run("enforces_cap_and_distinct_idempotency_keys", func(t *testing.T) {
		a, f, key := fixture(t)
		a.maxRetries = 2
		hash := digest(key)

		if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
			t.Fatalf("initial redeem failed: %d %s", w.Code, w.Body.String())
		}

		// Cancel #1 calls upstream and consumes 1 quota.
		if w := call(a, "/api/cancel", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
			t.Fatalf("cancel 1 failed: %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 1 || f.canceled[0] != "v1" {
			t.Fatalf("expected upstream cancel for v1, got %v", f.canceled)
		}

		// Repeat cancel is idempotent and does not consume extra quota or call upstream.
		if w := call(a, "/api/cancel", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
			t.Fatalf("repeat cancel failed: %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 1 {
			t.Fatalf("repeat cancel should not hit upstream again: %v", f.canceled)
		}

		// Re-redeem 1 -> v2.
		if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
			t.Fatalf("re-redeem 1 failed: %d %s", w.Code, w.Body.String())
		}
		if _, ok := f.purchases[attemptKey(hash, 0, 1)]; !ok {
			t.Fatal("missing idempotency key for cancel cycle 1")
		}

		// Cancel #2 calls upstream and reaches cap (2/2).
		if w := call(a, "/api/cancel", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
			t.Fatalf("cancel 2 failed: %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 2 || f.canceled[1] != "v2" {
			t.Fatalf("expected upstream cancel for v2, got %v", f.canceled)
		}

		// Re-redeem 2 -> v3.
		if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
			t.Fatalf("re-redeem 2 failed: %d %s", w.Code, w.Body.String())
		}
		if _, ok := f.purchases[attemptKey(hash, 0, 2)]; !ok {
			t.Fatal("missing idempotency key for cancel cycle 2")
		}

		// Cancel #3 must be rejected with 409 before calling upstream Cancel.
		if w := call(a, "/api/cancel", key); w.Code != 409 || !strings.Contains(w.Body.String(), "主动取消次数已达上限") {
			t.Fatalf("expected 409 cancel cap, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 2 || len(f.purchases) != 3 {
			t.Fatalf("unexpected upstream calls after cap: canceled=%v purchases=%d", f.canceled, len(f.purchases))
		}

		var state, reservationID string
		var retries, cancels, cancelUsed int
		if err := a.db.QueryRow("SELECT state,retries,cancels,cancel_used,reservation_id FROM keys WHERE hash=?", hash).Scan(&state, &retries, &cancels, &cancelUsed, &reservationID); err != nil {
			t.Fatal(err)
		}
		if state != "waiting" || retries != 0 || cancels != 2 || cancelUsed != 2 || reservationID != "v3" {
			t.Fatalf("unexpected row state: state=%q retries=%d cancels=%d cancel_used=%d reservation_id=%q", state, retries, cancels, cancelUsed, reservationID)
		}
	})

	t.Run("disabled_when_max_retries_zero", func(t *testing.T) {
		a, f, key := fixture(t)
		a.maxRetries = 0
		if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
			t.Fatalf("initial redeem failed: %d %s", w.Code, w.Body.String())
		}
		if w := call(a, "/api/cancel", key); w.Code != 409 || !strings.Contains(w.Body.String(), "未开启主动取消") {
			t.Fatalf("expected 409 when MAX_RETRIES=0, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatalf("upstream cancel called when MAX_RETRIES=0: %v", f.canceled)
		}
		var state string
		if err := a.db.QueryRow("SELECT state FROM keys WHERE hash=?", digest(key)).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "waiting" {
			t.Fatalf("expected waiting state, got %q", state)
		}
	})
}

func TestTimeoutDoesNotConsumeCancelCapAndWorksAfterCap(t *testing.T) {
	a, f, key := fixture(t)
	p := &cancelStateProvider{fakeProvider: f, state: "verificationPending"}
	a.provider = p
	a.maxRetries = 1
	hash := digest(key)

	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem 1: %d %s", w.Code, w.Body.String())
	}

	// Timeout on v1 does not consume cancel quota; re-redeem gives v2.
	p.state = "verificationTimedOut"
	if w := call(a, "/api/status", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"timed_out"`) {
		t.Fatalf("status timeout 1: %d %s", w.Code, w.Body.String())
	}
	p.state = "verificationPending"
	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("re-redeem after timeout 1 failed: %d %s", w.Code, w.Body.String())
	}

	// Cancel v2 consumes the single cancel quota (1/1); re-redeem gives v3.
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel v2: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem v3 after cancel: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 1, 1)]; !ok {
		t.Fatal("missing idempotency key for (retries=1, cancels=1)")
	}

	// Cancel v3 is rejected (1/1 used).
	if w := call(a, "/api/cancel", key); w.Code != 409 {
		t.Fatalf("expected 409 on second cancel, got %d %s", w.Code, w.Body.String())
	}

	// Even after cancel quota is exhausted, timeout on v3 still allows re-redeem to v4.
	p.state = "verificationTimedOut"
	if w := call(a, "/api/status", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"timed_out"`) {
		t.Fatalf("status timeout 2: %d %s", w.Code, w.Body.String())
	}
	p.state = "verificationPending"
	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("re-redeem after timeout 2 should succeed even when cancel quota exhausted: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 2, 1)]; !ok {
		t.Fatal("missing idempotency key for (retries=2, cancels=1)")
	}

	var retries, cancels, cancelUsed int
	if err := a.db.QueryRow("SELECT retries,cancels,cancel_used FROM keys WHERE hash=?", hash).Scan(&retries, &cancels, &cancelUsed); err != nil {
		t.Fatal(err)
	}
	if retries != 2 || cancels != 1 || cancelUsed != 1 || len(f.purchases) != 4 {
		t.Fatalf("unexpected counts: retries=%d cancels=%d cancel_used=%d purchases=%d", retries, cancels, cancelUsed, len(f.purchases))
	}
}

func TestConcurrentRedeemAfterCancelBuysOnce(t *testing.T) {
	a, f, key := fixture(t)
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatal(w.Body.String())
	}

	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = call(a, "/api/redeem", key).Code
		}(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("concurrent redeem %d returned %d", i, code)
		}
	}
	if len(f.purchases) != 2 {
		t.Fatalf("expected 2 purchases total, got %d", len(f.purchases))
	}
}

func TestCancelRejectedForInvalidStatesAndRentals(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		a, f, key := fixture(t)
		if w := call(a, "/api/cancel", key); w.Code != 409 {
			t.Fatalf("expected 409 for ready, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatal("upstream cancel called for ready key")
		}
	})

	t.Run("used", func(t *testing.T) {
		a, f, key := fixture(t)
		a.db.Exec("UPDATE keys SET state='used',reservation_id='v1'")
		if w := call(a, "/api/cancel", key); w.Code != 409 {
			t.Fatalf("expected 409 for used, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatal("upstream cancel called for used key")
		}
	})

	t.Run("timed_out", func(t *testing.T) {
		a, f, key := fixture(t)
		a.db.Exec("UPDATE keys SET state='timed_out',reservation_id='v1'")
		if w := call(a, "/api/cancel", key); w.Code != 409 {
			t.Fatalf("expected 409 for timed_out, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatal("upstream cancel called for timed_out key")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		a, f, key := fixture(t)
		a.db.Exec("UPDATE keys SET state='disabled'")
		if w := call(a, "/api/cancel", key); w.Code != 403 {
			t.Fatalf("expected 403 for disabled, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatal("upstream cancel called for disabled key")
		}
	})

	t.Run("rental_ready_and_active", func(t *testing.T) {
		a, f, key := rentalFixture(t)
		if w := call(a, "/api/cancel", key); w.Code != 400 {
			t.Fatalf("expected 400 for ready rental, got %d %s", w.Code, w.Body.String())
		}
		if w := call(a, "/api/redeem", key); w.Code != 200 {
			t.Fatalf("rental redeem: %d %s", w.Code, w.Body.String())
		}
		if w := call(a, "/api/cancel", key); w.Code != 400 {
			t.Fatalf("expected 400 for active rental, got %d %s", w.Code, w.Body.String())
		}
		if len(f.canceled) != 0 {
			t.Fatal("upstream cancel called for rental")
		}
	})
}

func TestCancelUpstream4xxRefreshesAnd5xxReturns502(t *testing.T) {
	t.Run("sms_arrived_becomes_used", func(t *testing.T) {
		a, f, key := fixture(t)
		p := &cancelStateProvider{fakeProvider: f}
		a.provider = p
		call(a, "/api/redeem", key)

		p.cancelErr = &UpstreamError{Status: 400, Code: "AlreadyCompleted"}
		f.sms = []SMS{{Code: "888888", Content: "code 888888"}}
		w := call(a, "/api/cancel", key)
		if w.Code != 409 || !strings.Contains(w.Body.String(), "验证码已收到") {
			t.Fatalf("expected 409 used message, got %d %s", w.Code, w.Body.String())
		}
		var state, code string
		a.db.QueryRow("SELECT state,code FROM keys WHERE hash=?", digest(key)).Scan(&state, &code)
		if state != "used" || code != "888888" {
			t.Fatalf("expected key refreshed to used, got state=%q code=%q", state, code)
		}
	})

	t.Run("already_canceled_upstream_returns_200", func(t *testing.T) {
		a, f, key := fixture(t)
		p := &cancelStateProvider{fakeProvider: f}
		a.provider = p
		call(a, "/api/redeem", key)

		p.cancelErr = &UpstreamError{Status: 400, Code: "AlreadyCanceled"}
		p.state = "verificationCanceled"
		w := call(a, "/api/cancel", key)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
			t.Fatalf("expected 200 canceled, got %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("still_waiting_409_with_code", func(t *testing.T) {
		a, f, key := fixture(t)
		p := &cancelStateProvider{fakeProvider: f}
		a.provider = p
		call(a, "/api/redeem", key)

		p.cancelErr = &UpstreamError{Status: 400, Code: "CannotCancelYet"}
		p.state = "verificationPending"
		w := call(a, "/api/cancel", key)
		if w.Code != 409 || !strings.Contains(w.Body.String(), "CannotCancelYet") {
			t.Fatalf("expected 409 with error code, got %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("network_or_5xx_returns_502", func(t *testing.T) {
		a, f, key := fixture(t)
		p := &cancelStateProvider{fakeProvider: f}
		a.provider = p
		call(a, "/api/redeem", key)

		p.cancelErr = errors.New("dial timeout")
		w := call(a, "/api/cancel", key)
		if w.Code != 502 {
			t.Fatalf("expected 502, got %d %s", w.Code, w.Body.String())
		}
		var state string
		a.db.QueryRow("SELECT state FROM keys WHERE hash=?", digest(key)).Scan(&state)
		if state != "waiting" {
			t.Fatalf("state changed on 502: %q", state)
		}
	})
}

func TestTVCancelContract(t *testing.T) {
	var authCount, cancelCalls int
	var gotAuth string
	var statusToReturn = 200
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pub/v2/auth":
			authCount++
			w.Write([]byte(`{"token":"bearer-token","expiresAt":"2099-01-01T00:00:00Z"}`))
		case "/api/pub/v2/verifications/v1/cancel":
			if r.Method != "POST" {
				t.Errorf("unexpected method: %s", r.Method)
			}
			cancelCalls++
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(statusToReturn)
			if statusToReturn >= 400 {
				w.Write([]byte(`{"errorCode":"CannotCancel","errorDescription":"too early"}`))
			}
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()

	p := &TV{Base: s.URL, Key: "api-key", Username: "u@example.com", Client: s.Client()}
	if err := p.Cancel(context.Background(), "v1"); err != nil {
		t.Fatalf("expected 200 cancel success, got %v", err)
	}
	if authCount != 1 || cancelCalls != 1 || gotAuth != "Bearer bearer-token" {
		t.Fatalf("unexpected contract call state: auth=%d cancel=%d authHeader=%q", authCount, cancelCalls, gotAuth)
	}

	statusToReturn = 400
	err := p.Cancel(context.Background(), "v1")
	upstream, ok := err.(*UpstreamError)
	if !ok || upstream.Status != 400 || upstream.Code != "CannotCancel" {
		t.Fatalf("expected UpstreamError 400 CannotCancel, got %#v", err)
	}
}

func TestCancelUsesCDKeyRateLimitAndHidesFullKey(t *testing.T) {
	a, _, key := fixture(t)
	a.keyLimitPerMin = 2
	a.limitPerMin = 100
	call(a, "/api/redeem", key)

	w := post(a.routes(), "/api/cancel", `{"key":"`+key+`"}`, "1.2.3.4")
	if w.Code != 200 {
		t.Fatalf("first cancel should succeed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "fullKey") || strings.Contains(w.Body.String(), key) {
		t.Fatalf("full key leaked in cancel response: %s", w.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}

	// Third request (second cancel) in the same minute hits the per-key rate limit.
	w = post(a.routes(), "/api/cancel", `{"key":"`+key+`"}`, "1.2.3.4")
	if w.Code != 429 {
		t.Fatalf("expected 429 on second cancel, got %d %s", w.Code, w.Body.String())
	}

	// Another CD Key on the same IP is unaffected.
	other := randomKey("RELAY", "openai")
	a.db.Exec("INSERT INTO keys(hash,hint,service,state,reservation_id) VALUES(?,?,?,?,?)", digest(other), "hint", "openai", "waiting", "v99")
	if w := post(a.routes(), "/api/cancel", `{"key":"`+other+`"}`, "1.2.3.4"); w.Code != 200 {
		t.Fatalf("other key should not be rate-limited: %d %s", w.Code, w.Body.String())
	}
}

func TestAdminResetRetriesRestoresCancelQuota(t *testing.T) {
	a, f, key := fixture(t)
	a.maxRetries = 2
	hash := digest(key)

	// Exhaust 2 cancels (v1, v2) and sit on v3 waiting.
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem 1: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel 1: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem 2: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel 2: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem 3: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/cancel", key); w.Code != 409 {
		t.Fatalf("expected 409 after exhausting 2 cancels, got %d %s", w.Code, w.Body.String())
	}

	var id int64
	if err := a.db.QueryRow("SELECT id FROM keys WHERE hash=?", hash).Scan(&id); err != nil {
		t.Fatal(err)
	}

	// Admin endpoint requires authorization.
	unauthReq := httptest.NewRequest("POST", "/api/admin/reset-retries", strings.NewReader(`{"id":`+strconv.FormatInt(id, 10)+`}`))
	unauthW := httptest.NewRecorder()
	a.routes().ServeHTTP(unauthW, unauthReq)
	if unauthW.Code != 401 {
		t.Fatalf("expected 401 without auth, got %d", unauthW.Code)
	}

	// Reset quota via admin API.
	resetReq := httptest.NewRequest("POST", "/api/admin/reset-retries", strings.NewReader(`{"id":`+strconv.FormatInt(id, 10)+`}`))
	resetReq.Header.Set("Authorization", "Bearer test-admin")
	resetW := httptest.NewRecorder()
	a.routes().ServeHTTP(resetW, resetReq)
	if resetW.Code != 200 || !strings.Contains(resetW.Body.String(), `"ok":true`) {
		t.Fatalf("expected 200 on reset-retries, got %d %s", resetW.Code, resetW.Body.String())
	}

	// Paginated list exposes maxRetries=2 and cancelUsed=0 while DB cancels remains 2.
	listReq := httptest.NewRequest("GET", "/api/admin/keys?page=1", nil)
	listReq.Header.Set("Authorization", "Bearer test-admin")
	listW := httptest.NewRecorder()
	a.routes().ServeHTTP(listW, listReq)
	if listW.Code != 200 {
		t.Fatalf("admin list failed: %d %s", listW.Code, listW.Body.String())
	}
	var listResp struct {
		Items      []adminKey `json:"items"`
		MaxRetries int        `json:"maxRetries"`
	}
	if err := json.Unmarshal(listW.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.MaxRetries != 2 || len(listResp.Items) != 1 || listResp.Items[0].CancelUsed != 0 {
		t.Fatalf("unexpected admin list payload: maxRetries=%d items=%+v", listResp.MaxRetries, listResp.Items)
	}
	var cancels, cancelUsed int
	if err := a.db.QueryRow("SELECT cancels,cancel_used FROM keys WHERE id=?", id).Scan(&cancels, &cancelUsed); err != nil {
		t.Fatal(err)
	}
	if cancels != 2 || cancelUsed != 0 {
		t.Fatalf("expected cancels=2 cancel_used=0 after reset, got cancels=%d cancel_used=%d", cancels, cancelUsed)
	}

	// Fresh 2-cancel quota works with monotonic cancels (3 and 4) for distinct idempotency keys.
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel v3 after reset failed: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem v4 after reset failed: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 0, 3)]; !ok {
		t.Fatal("missing idempotency key for cancel cycle 3")
	}
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel v4 after reset failed: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem v5 after reset failed: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 0, 4)]; !ok {
		t.Fatal("missing idempotency key for cancel cycle 4")
	}
	if w := call(a, "/api/cancel", key); w.Code != 409 {
		t.Fatalf("expected 409 after exhausting reset quota, got %d %s", w.Code, w.Body.String())
	}
	if len(f.canceled) != 4 {
		t.Fatalf("expected 4 upstream cancels total, got %v", f.canceled)
	}

	// Error cases: nonexistent -> 404; used/disabled/rental -> 409.
	callAdminReset := func(targetID int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/admin/reset-retries", strings.NewReader(`{"id":`+strconv.FormatInt(targetID, 10)+`}`))
		r.Header.Set("Authorization", "Bearer test-admin")
		rec := httptest.NewRecorder()
		a.routes().ServeHTTP(rec, r)
		return rec
	}
	if w := callAdminReset(99999); w.Code != 404 {
		t.Fatalf("expected 404 for nonexistent id, got %d %s", w.Code, w.Body.String())
	}
	for _, blockedState := range []string{"used", "disabled"} {
		otherKey := randomKey("RELAY", "openai")
		res, err := a.db.Exec("INSERT INTO keys(hash,hint,service,state) VALUES(?,?,?,?)", digest(otherKey), "hint", "openai", blockedState)
		if err != nil {
			t.Fatal(err)
		}
		otherID, _ := res.LastInsertId()
		if w := callAdminReset(otherID); w.Code != 409 {
			t.Fatalf("expected 409 for %s key, got %d %s", blockedState, w.Code, w.Body.String())
		}
	}
	ra, _, rkey := rentalFixture(t)
	var rid int64
	if err := ra.db.QueryRow("SELECT id FROM keys WHERE hash=?", digest(rkey)).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	rReq := httptest.NewRequest("POST", "/api/admin/reset-retries", strings.NewReader(`{"id":`+strconv.FormatInt(rid, 10)+`}`))
	rReq.Header.Set("Authorization", "Bearer test-admin")
	rW := httptest.NewRecorder()
	ra.routes().ServeHTTP(rW, rReq)
	if rW.Code != 409 {
		t.Fatalf("expected 409 for rental key, got %d %s", rW.Code, rW.Body.String())
	}
}
