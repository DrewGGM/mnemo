package httpapi

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// Token buckets, in memory, so they hold for one instance only (AD-6,
// AR-5). Every key gets keyRate requests a second with bursts of keyBurst;
// every client address gets failRate failed authentications a second with
// bursts of failBurst, because a request without a valid key has no key to
// be counted against (TH-6); past that rate a failure is answered 429.
const (
	keyRate   = 50
	keyBurst  = 100
	failRate  = 1
	failBurst = 20
	// maxBuckets bounds the memory of a limiter; past it, the buckets that
	// have refilled are forgotten.
	maxBuckets = 10000
)

type limiter struct {
	rate, burst float64
	mu          sync.Mutex
	buckets     map[string]*bucket
	swept       time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newLimiter(rate, burst float64) *limiter {
	return &limiter{rate: rate, burst: burst, buckets: make(map[string]*bucket)}
}

// take spends a token of key and returns zero or, if key has none left,
// how long until it has one, without spending.
func (l *limiter) take(key string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		l.forgetRefilled(now)
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	// Callers read the clock before the lock, so now can be a little older
	// than the bucket's last update.
	if now.After(b.at) {
		b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
		b.at = now
	}
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	}
	b.tokens--
	return 0
}

// forgetRefilled drops the buckets that are full again once the limiter
// holds maxBuckets, at most once a second: a full bucket is the same as no
// bucket. If none is full, the new key is still tracked; the map then
// outgrows maxBuckets only while that many clients are being limited at once.
func (l *limiter) forgetRefilled(now time.Time) {
	if len(l.buckets) < maxBuckets || now.Sub(l.swept) < time.Second {
		return
	}
	l.swept = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// rateLimited answers 429 RATE_LIMITED with Retry-After in whole seconds,
// rounded up.
func rateLimited(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests; retry after the time in Retry-After")
}

// clientAddr is the address the connection comes from, and for IPv6 its
// /64, which one client usually holds whole. Forwarding headers are not
// read: a client could write any address there, so behind a proxy every
// client shares the proxy's bucket of failed authentications.
func clientAddr(r *http.Request) string {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	ip := ap.Addr().Unmap()
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}
