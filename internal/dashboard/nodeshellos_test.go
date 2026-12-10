package dashboard

import (
	"net/http"
	"strings"
	"testing"
)

// nodesByOS makes the fake apiserver answer a Node read with the operating
// system given for that node, refuse the read of a node mapped to "", and
// answer everything else as it always does.
func nodesByOS(h *harness, os map[string]string) {
	h.reply = func(w http.ResponseWriter, r *http.Request) {
		name, isNode := strings.CutPrefix(r.URL.Path, "/api/v1/nodes/")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case !isNode || r.Method != http.MethodGet:
			_, _ = w.Write([]byte(`{"kind":"Pod","apiVersion":"v1","metadata":{"name":"proxied"}}`))
		case os[name] == "":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
		default:
			_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1","metadata":{"name":"` + name +
				`"},"status":{"nodeInfo":{"operatingSystem":"` + os[name] + `"}}}`))
		}
	}
}

// shellOn sends a host shell create for node, as a pod or as the Job the SPA
// posts, and returns the response.
func shellOn(t *testing.T, h *harness, asJob bool, node string) *http.Response {
	t.Helper()
	path, body := "/k8s/api/v1/namespaces/default/pods", nodeShellPodJSON
	if asJob {
		path, body = "/k8s/apis/batch/v1/namespaces/default/jobs", nodeShellJobJSON
	}
	return h.do(t, http.MethodPost, path, strings.Replace(body, `"nodeName":"n1"`, `"nodeName":"`+node+`"`, 1))
}

// TestNodeShellIsRefusedOnAWindowsNode: with the node shell on, a host shell
// aimed at a Windows node is refused by the Node's operating system, before
// the apiserver is asked to create anything, as a pod and as the SPA's Job.
func TestNodeShellIsRefusedOnAWindowsNode(t *testing.T) {
	for _, asJob := range []bool{false, true} {
		h := newHarness(t, true)
		nodesByOS(h, map[string]string{"win1": "windows", "n1": "linux"})
		if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
			t.Fatalf("login: got %d", got)
		}
		resp := shellOn(t, h, asJob, "win1")
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("job=%v: got %d, want 403 (%s)", asJob, resp.StatusCode, body)
		}
		for _, want := range []string{"not available on Windows nodes", "win1", "node-shell-windows"} {
			if !strings.Contains(body, want) {
				t.Errorf("job=%v: the refusal is missing %q: %s", asJob, want, body)
			}
		}
		for _, seen := range h.seen {
			if seen.Method != http.MethodGet {
				t.Errorf("job=%v: the apiserver received %s %s for a refused shell", asJob, seen.Method, seen.Path)
			}
		}
		read := h.last(t)
		if read.Path != "/api/v1/nodes/win1" || read.Header.Get("Authorization") != "Bearer "+goodToken {
			t.Errorf("job=%v: the Node was read as %s with %q, want /api/v1/nodes/win1 with the session's own token",
				asJob, read.Path, read.Header.Get("Authorization"))
		}
	}
}

// TestNodeShellIsForwardedWhereTheNodeIsNotKnownToBeWindows: a Linux node's
// shell goes through with its body intact, and so does one whose Node the
// caller may not read: the refusal is a courtesy, and never the reason a
// shell that would have worked does not.
func TestNodeShellIsForwardedWhereTheNodeIsNotKnownToBeWindows(t *testing.T) {
	for _, node := range []string{"n1", "unreadable"} {
		h := newHarness(t, true)
		nodesByOS(h, map[string]string{"win1": "windows", "n1": "linux"})
		if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
			t.Fatalf("login: got %d", got)
		}
		resp := shellOn(t, h, true, node)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: got %d, want the create forwarded (%s)", node, resp.StatusCode, bodyOf(t, resp))
		}
		got := h.last(t)
		if got.Method != http.MethodPost || !strings.Contains(got.Body, `"nodeName":"`+node+`"`) || !strings.Contains(got.Body, `"hostPID":true`) {
			t.Errorf("%s: the apiserver received %s %q, want the Job create intact", node, got.Method, got.Body)
		}
	}
}

// TestWindowsNodeShellCheckLeavesOtherCreatesAlone: a pod that is not a host
// shell costs no Node read, on any node, and with the node shell off the
// existing gate answers before any is made.
func TestWindowsNodeShellCheckLeavesOtherCreatesAlone(t *testing.T) {
	h := newHarness(t, true)
	nodesByOS(h, map[string]string{"win1": "windows"})
	if got := h.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("login: got %d", got)
	}
	ordinary := `{"apiVersion":"v1","kind":"Pod","metadata":{"generateName":"web-"},"spec":{"nodeName":"win1","containers":[{"name":"c","image":"example/web:1"}]}}`
	if resp := h.do(t, http.MethodPost, "/k8s/api/v1/namespaces/default/pods", ordinary); resp.StatusCode != http.StatusOK {
		t.Fatalf("an ordinary pod on a Windows node: got %d (%s)", resp.StatusCode, bodyOf(t, resp))
	}
	for _, seen := range h.seen {
		if strings.HasPrefix(seen.Path, "/api/v1/nodes/") {
			t.Errorf("an ordinary pod create read %s", seen.Path)
		}
	}

	off := newHarness(t, false)
	nodesByOS(off, map[string]string{"win1": "windows"})
	if got := off.login(t, goodToken).StatusCode; got != http.StatusOK {
		t.Fatalf("login: got %d", got)
	}
	resp := shellOn(t, off, true, "win1")
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "node-shell-disabled") {
		t.Errorf("node shell off: got %d %s, want the disabled refusal", resp.StatusCode, body)
	}
	if len(off.seen) != 0 {
		t.Errorf("node shell off: the apiserver received %d request(s)", len(off.seen))
	}
}
