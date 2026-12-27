package dashboard

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestLogoutEndsACopiedCookie(t *testing.T) {
	h := newHarness(t, false)
	if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("login: got %d", got)
	}
	copied, copiedCSRF := h.jar, h.csrf

	// A second session of the same user must outlive the first one's sign-out.
	if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("second login: got %d", got)
	}
	other, otherCSRF := h.jar, h.csrf

	h.jar, h.csrf = copied, copiedCSRF
	if got := h.do(t, http.MethodPost, "/api/v1/logout", "").StatusCode; got != http.StatusNoContent {
		t.Fatalf("logout: got %d", got)
	}
	for _, path := range []string{"/api/v1/me", secretSummariesPath, "/k8s/api/v1/pods"} {
		if got := h.do(t, http.MethodGet, path, "").StatusCode; got != http.StatusUnauthorized {
			t.Errorf("GET %s with a cookie copied before sign-out: got %d, want 401", path, got)
		}
	}
	if len(h.seen) != 0 {
		t.Errorf("the apiserver saw %d request(s) from a signed-out session", len(h.seen))
	}

	h.jar, h.csrf = other, otherCSRF
	if got := h.do(t, http.MethodGet, "/api/v1/me", "").StatusCode; got != http.StatusOK {
		t.Errorf("/me with the user's other session: got %d, want 200", got)
	}
}

func TestLogoutClosesTheStreamsTheSessionOpened(t *testing.T) {
	h := newHarness(t, false)
	h.reply = func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("login: got %d", got)
	}
	watch := h.do(t, http.MethodGet, "/k8s/api/v1/pods?watch=true", "")
	first := make([]byte, len("first\n"))
	if _, err := io.ReadFull(watch.Body, first); err != nil {
		t.Fatalf("read the watch: %v", err)
	}
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, watch.Body)
		close(ended)
	}()

	if got := h.do(t, http.MethodPost, "/api/v1/logout", "").StatusCode; got != http.StatusNoContent {
		t.Fatalf("logout: got %d", got)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the watch is still open after sign-out")
	}
}

// A request the apiserver has not answered yet must say the session ended, not
// come back as an empty success.
func TestLogoutAnswersAPendingRequestWith401(t *testing.T) {
	h := newHarness(t, false)
	arrived := make(chan struct{})
	h.reply = func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done()
	}
	if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("login: got %d", got)
	}
	req, err := http.NewRequest(http.MethodGet, h.dash.URL+"/k8s/api/v1/pods", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range h.jar {
		req.AddCookie(c)
	}
	status := make(chan int, 1)
	go func() {
		resp, err := h.dash.Client().Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	<-arrived
	if got := h.do(t, http.MethodPost, "/api/v1/logout", "").StatusCode; got != http.StatusNoContent {
		t.Fatalf("logout: got %d", got)
	}
	select {
	case got := <-status:
		if got != http.StatusUnauthorized {
			t.Fatalf("the pending request: got %d, want 401", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pending request is still open after sign-out")
	}
}

func TestRevokedSessionsAreForgottenOnceExpired(t *testing.T) {
	m := testSessions(t)
	now := time.Now()
	m.now = func() time.Time { return now }
	_, old, err := m.issue("a", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	m.revoke(old)
	now = now.Add(m.ttl + time.Second)
	_, fresh, err := m.issue("a", nil, "t")
	if err != nil {
		t.Fatal(err)
	}
	m.revoke(fresh)
	if _, kept := m.revoked[old.Nonce]; kept || len(m.revoked) != 1 {
		t.Errorf("revoked holds %d sessions, want only the one that has not expired", len(m.revoked))
	}
}
