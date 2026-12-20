package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
)

func TestLimits_FailedAuthenticationsPerAddressReturn429(t *testing.T) {
	// A stopped clock refills nothing while the test runs.
	handler := NewServer(Deps{Memory: lazyMemory(t), now: func() time.Time { return past }})
	send := func(addr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/recall", strings.NewReader(`{"subject":"s","query":"x"}`))
		req.RemoteAddr = addr
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer mnemo_bad")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	for i := range failBurst {
		if rec := send("192.0.2.1:4000"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: status = %d, want 401", i+1, rec.Code)
		}
	}
	rec := send("192.0.2.1:4001")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("the 429 has no Retry-After")
	}
	wantError(t, rec, http.StatusTooManyRequests, "RATE_LIMITED")
	if rec := send("192.0.2.2:4000"); rec.Code != http.StatusUnauthorized {
		t.Errorf("another address: status = %d, want 401", rec.Code)
	}
	for range failBurst {
		send("[2001:db8::1]:4000")
	}
	if rec := send("[2001:db8::ffff]:4000"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("another address of the same IPv6 /64: status = %d, want 429", rec.Code)
	}
	if rec := send("[2001:db8:0:1::1]:4000"); rec.Code != http.StatusUnauthorized {
		t.Errorf("an address of another IPv6 /64: status = %d, want 401", rec.Code)
	}
}

func TestLimits_KeyOverItsRateReturns429(t *testing.T) {
	d := Deps{keys: newLimiter(1, 2), now: func() time.Time { return past }}
	allowed := func(key byte) (bool, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		return d.withinRate(rec, mnemo.Principal{KeyID: [16]byte{key}}), rec
	}
	first, _ := allowed(1)
	second, _ := allowed(1)
	third, rec := allowed(1)
	if !first || !second || third {
		t.Errorf("a key with a burst of 2 was allowed %v, %v, %v; want true, true, false", first, second, third)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("the 429 has no Retry-After")
	}
	wantError(t, rec, http.StatusTooManyRequests, "RATE_LIMITED")
	if other, _ := allowed(2); !other {
		t.Error("another key was limited by the first one's bucket")
	}
}

func TestLimits_RetryAfterRoundsUp(t *testing.T) {
	rec := httptest.NewRecorder()
	rateLimited(rec, 1100*time.Millisecond)
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After for 1.1 s = %q, want 2", got)
	}
}

func TestLimits_BucketRefillsAtItsRate(t *testing.T) {
	l := newLimiter(2, 1)
	if wait := l.take("k", past); wait != 0 {
		t.Fatalf("first take waits %v, want 0", wait)
	}
	if wait := l.take("k", past.Add(100*time.Millisecond)); wait < 399*time.Millisecond || wait > 400*time.Millisecond {
		t.Errorf("second take after 100 ms waits %v, want 400ms", wait)
	}
	if wait := l.take("k", past.Add(500*time.Millisecond)); wait != 0 {
		t.Errorf("take after a full refill waits %v, want 0", wait)
	}
	if wait := l.take("k", past.Add(400*time.Millisecond)); wait == 0 {
		t.Error("a take with an older time than the last one refilled the bucket")
	}
}

func TestLimits_RefilledBucketsAreForgotten(t *testing.T) {
	l := newLimiter(1, 1)
	for i := range maxBuckets {
		l.take(fmt.Sprint(i), past)
	}
	// Bucket 0 refills and spends again, so it is still limiting.
	l.take("0", past.Add(time.Second))
	l.take("new", past.Add(time.Second))
	if _, ok := l.buckets["0"]; !ok || len(l.buckets) != 2 {
		t.Errorf("%d buckets after every old one but 0 refilled, with 0 kept %v; want 2, true", len(l.buckets), ok)
	}
}
