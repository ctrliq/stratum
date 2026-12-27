package dashboard

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	loginRate  = 5
	loginBurst = 10
	// maxLoginBuckets bounds the limiter's memory.
	maxLoginBuckets = 4096

	loginPath = "/api/v1/login"
	// knownCookieName marks a browser that has signed in here before.
	knownCookieName = "stratum_known"
	knownCookieTTL  = 90 * 24 * time.Hour
)

// loginLimiter bounds how fast each client can make the dashboard call the
// apiserver without a session. One bucket for everyone would let a single
// client use it up and lock every other user out.
type loginLimiter struct {
	limit rate.Limit
	burst int

	mu      sync.Mutex
	buckets map[string]*rate.Limiter
}

func newLoginLimiter(limit rate.Limit, burst int) *loginLimiter {
	return &loginLimiter{limit: limit, burst: burst, buckets: map[string]*rate.Limiter{}}
}

func (l *loginLimiter) allow(client string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[client]
	if !ok {
		if len(l.buckets) >= maxLoginBuckets {
			l.evict()
		}
		b = rate.NewLimiter(l.limit, l.burst)
		l.buckets[client] = b
	}
	return b.Allow()
}

// evict drops every full bucket, which is no different from a new one. When
// none is full it drops an arbitrary one: refusing the newcomer instead would
// let whoever fills the map lock everyone else out.
func (l *loginLimiter) evict() {
	for client, b := range l.buckets {
		if b.Tokens() >= float64(l.burst) {
			delete(l.buckets, client)
		}
	}
	for client := range l.buckets {
		if len(l.buckets) < maxLoginBuckets {
			return
		}
		delete(l.buckets, client)
	}
}

// loginClient names the bucket a sign-in counts against. A browser that signed
// in before has its own; anyone else shares the one of the address they connect
// from. The address alone is not enough: behind a NodePort or a TLS proxy many
// users arrive from one address, and X-Forwarded-For is the caller's to choose.
func (m *sessions) loginClient(r *http.Request) string {
	if nonce, ok := m.knownBrowser(r); ok {
		return "known:" + nonce
	}
	ip := remoteIP(r)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "addr:" + ip
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		// One host commonly holds a whole /64.
		if p, err := addr.Prefix(64); err == nil {
			return "addr:" + p.String()
		}
	}
	return "addr:" + addr.String()
}

func (m *sessions) knownBrowser(r *http.Request) (nonce string, ok bool) {
	c, err := r.Cookie(knownCookieName)
	if err != nil {
		return "", false
	}
	nonce, mac, found := strings.Cut(c.Value, ".")
	if !found || nonce == "" || subtle.ConstantTimeCompare([]byte(mac), []byte(m.knownMAC(nonce))) != 1 {
		return "", false
	}
	return nonce, true
}

func (m *sessions) knownMAC(nonce string) string {
	h := hmac.New(sha256.New, m.key)
	h.Write([]byte("known:" + nonce))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// knownCookie is set by a successful sign-in and outlives sign-out. It grants
// nothing but a login bucket of its own. A browser that already has one keeps
// it, so signing in again does not earn another bucket.
func (m *sessions) knownCookie(r *http.Request) *http.Cookie {
	nonce, ok := m.knownBrowser(r)
	if !ok {
		nonce = rand.Text()
	}
	return &http.Cookie{
		Name:     knownCookieName,
		Value:    nonce + "." + m.knownMAC(nonce),
		Path:     loginPath,
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(knownCookieTTL.Seconds()),
	}
}
