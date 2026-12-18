package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestCancelCallsUpstreamAndAllowsUnlimitedReRedeem(t *testing.T) {
	a, f, key := fixture(t)
	a.maxRetries = 0
	hash := digest(key)

	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("initial redeem failed: %d %s", w.Code, w.Body.String())
	}

	// Cancel calls upstream and updates state.
	if w := call(a, "/api/cancel", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
		t.Fatalf("cancel failed: %d %s", w.Code, w.Body.String())
	}
	if len(f.canceled) != 1 || f.canceled[0] != "v1" {
		t.Fatalf("expected upstream cancel for v1, got %v", f.canceled)
	}

	// Repeat cancel is idempotent and does not call upstream again.
	if w := call(a, "/api/cancel", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`) {
		t.Fatalf("repeat cancel failed: %d %s", w.Code, w.Body.String())
	}
	if len(f.canceled) != 1 {
		t.Fatalf("repeat cancel should not hit upstream again: %v", f.canceled)
	}

	// Re-redeem after cancel even when MAX_RETRIES=0.
	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("re-redeem 1 failed: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 0, 1)]; !ok {
		t.Fatal("missing idempotency key for cancel cycle 1")
	}

	// Second cancel and second re-redeem.
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("second cancel failed: %d %s", w.Code, w.Body.String())
	}
	if len(f.canceled) != 2 || f.canceled[1] != "v2" {
		t.Fatalf("expected upstream cancel for v2, got %v", f.canceled)
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("re-redeem 2 failed: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 0, 2)]; !ok {
		t.Fatal("missing idempotency key for cancel cycle 2")
	}
	if len(f.purchases) != 3 {
		t.Fatalf("expected 3 purchases, got %d", len(f.purchases))
	}

	var retries, cancels int
	var reservationID string
	if err := a.db.QueryRow("SELECT retries,cancels,reservation_id FROM keys WHERE hash=?", hash).Scan(&retries, &cancels, &reservationID); err != nil {
		t.Fatal(err)
	}
	if retries != 0 || cancels != 2 || reservationID != "v3" {
		t.Fatalf("unexpected row state: retries=%d cancels=%d reservation_id=%q", retries, cancels, reservationID)
	}
}

func TestCancelDoesNotConsumeMaxRetries(t *testing.T) {
	a, f, key := fixture(t)
	p := &cancelStateProvider{fakeProvider: f, state: "verificationPending"}
	a.provider = p
	a.maxRetries = 1
	hash := digest(key)

	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem 1: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/cancel", key); w.Code != 200 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "/api/redeem", key); w.Code != 200 {
		t.Fatalf("redeem after cancel: %d %s", w.Code, w.Body.String())
	}

	// Now timeout happens on v2; MAX_RETRIES=1 must still allow one retry.
	p.state = "verificationTimedOut"
	if w := call(a, "/api/status", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"timed_out"`) {
		t.Fatalf("status timeout: %d %s", w.Code, w.Body.String())
	}
	p.state = "verificationPending"
	if w := call(a, "/api/redeem", key); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"waiting"`) {
		t.Fatalf("retry after timeout should succeed: %d %s", w.Code, w.Body.String())
	}
	if _, ok := f.purchases[attemptKey(hash, 1, 1)]; !ok {
		t.Fatal("missing idempotency key for (retries=1, cancels=1)")
	}

	// Another timeout hits MAX_RETRIES=1 limit.
	p.state = "verificationTimedOut"
	call(a, "/api/status", key)
	if w := call(a, "/api/redeem", key); w.Code != 409 || !strings.Contains(w.Body.String(), "重新兑换次数已用完") {
		t.Fatalf("expected 409 retry cap, got %d %s", w.Code, w.Body.String())
	}

	var retries, cancels int
	a.db.QueryRow("SELECT retries,cancels FROM keys WHERE hash=?", hash).Scan(&retries, &cancels)
	if retries != 1 || cancels != 1 || len(f.purchases) != 3 {
		t.Fatalf("unexpected counts: retries=%d cancels=%d purchases=%d", retries, cancels, len(f.purchases))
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
