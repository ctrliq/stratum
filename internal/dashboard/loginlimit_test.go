package dashboard

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/time/rate"
)

// loginFrom drives the real routes as a client at addr, carrying cookies.
func loginFrom(h *harness, addr, token string, cookies ...*http.Cookie) *http.Response {
	req := httptest.NewRequest(http.MethodPost, loginPath, strings.NewReader(`{"token":"`+token+`"}`))
	req.RemoteAddr = addr
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.srv.routes().ServeHTTP(w, req)
	return w.Result()
}

func knownCookieOf(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == knownCookieName {
			return c
		}
	}
	t.Fatal("a successful sign-in set no known-browser cookie")
	return nil
}

func TestOneClientCannotUseUpEveryonesSignIns(t *testing.T) {
	h := newHarness(t, false)
	h.srv.logins = newLoginLimiter(0, 2)

	const flooder, shared = "198.51.100.7:1000", "203.0.113.9:2000"
	known := knownCookieOf(t, loginFrom(h, shared, goodToken))
	for range 5 {
		loginFrom(h, flooder, "wrong")
		loginFrom(h, shared, "wrong")
	}
	if got := loginFrom(h, flooder, goodToken).StatusCode; got != http.StatusTooManyRequests {
		t.Fatalf("the flooding client: got %d, want 429", got)
	}
	if got := loginFrom(h, "198.51.100.8:1000", goodToken).StatusCode; got != http.StatusOK {
		t.Errorf("a client at another address: got %d, want 200", got)
	}
	if got := loginFrom(h, shared, goodToken).StatusCode; got != http.StatusTooManyRequests {
		t.Errorf("a new browser behind the flooded address: got %d, want 429", got)
	}
	if got := loginFrom(h, shared, goodToken, known).StatusCode; got != http.StatusOK {
		t.Errorf("a known browser behind the flooded address: got %d, want 200", got)
	}
	forged := &http.Cookie{Name: knownCookieName, Value: "nonce." + strings.Repeat("A", 43)}
	if got := loginFrom(h, shared, goodToken, forged).StatusCode; got != http.StatusTooManyRequests {
		t.Errorf("a forged known-browser cookie: got %d, want 429", got)
	}
}

func TestAKnownBrowserKeepsOneBucket(t *testing.T) {
	h := newHarness(t, false)
	first := knownCookieOf(t, loginFrom(h, "203.0.113.9:1", goodToken))
	if again := knownCookieOf(t, loginFrom(h, "203.0.113.9:1", goodToken, first)); again.Value != first.Value {
		t.Error("signing in again earned the browser another bucket")
	}
	if first.Path != loginPath || !first.HttpOnly || first.SameSite != http.SameSiteStrictMode {
		t.Errorf("known-browser cookie = %+v, want HttpOnly, SameSite=Strict and only sent to %s", first, loginPath)
	}
}

func TestLoginClientGroupsAnIPv6Host(t *testing.T) {
	m := testSessions(t)
	client := func(addr string) string {
		r := httptest.NewRequest(http.MethodPost, loginPath, nil)
		r.RemoteAddr = addr
		return m.loginClient(r)
	}
	if a, b := client("[2001:db8:1:2::1]:1"), client("[2001:db8:1:2:ffff::9]:2"); a != b {
		t.Errorf("two addresses of one /64 count apart: %q, %q", a, b)
	}
	if a, b := client("[2001:db8:1:2::1]:1"), client("[2001:db8:1:3::1]:1"); a == b {
		t.Errorf("two /64s share the bucket %q", a)
	}
	if a, b := client("192.0.2.1:1"), client("192.0.2.2:1"); a == b {
		t.Errorf("two IPv4 addresses share the bucket %q", a)
	}
	if a, b := client("192.0.2.1:1"), client("[::ffff:192.0.2.1]:1"); a != b {
		t.Errorf("one IPv4 address counts apart in its two spellings: %q, %q", a, b)
	}
}

func TestLoginLimiterIsBoundedAndNeverRefusesANewClient(t *testing.T) {
	for _, limit := range []rate.Limit{0, rate.Inf} {
		l := newLoginLimiter(limit, 1)
		for i := range maxLoginBuckets + 50 {
			if !l.allow(fmt.Sprint(i)) {
				t.Fatalf("limit %v: new client %d was refused", limit, i)
			}
		}
		if len(l.buckets) > maxLoginBuckets {
			t.Errorf("limit %v: %d buckets, want at most %d", limit, len(l.buckets), maxLoginBuckets)
		}
	}
}
