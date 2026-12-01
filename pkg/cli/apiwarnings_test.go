package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/ktesting"
)

// An apiserver deprecation warning names an API that stratum itself calls,
// which the admin running the command cannot act on. Every other warning,
// such as a PodSecurity one, still prints.
func TestStratumCommandsDropAPIDeprecationWarnings(t *testing.T) {
	t.Cleanup(func() { rest.SetDefaultWarningHandlerWithContext(rest.WarningLogger{}) })
	root := NewRootCommand()
	root.PersistentPreRun(root, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Warning", `299 - "v1 Endpoints is deprecated in v1.33+; use discovery.k8s.io/v1 EndpointSlice"`)
		w.Header().Add("Warning", `299 - "would violate PodSecurity \"restricted:latest\": privileged"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"default"}}`)
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	logger := ktesting.NewLogger(t, ktesting.NewConfig(ktesting.BufferLogs(true)))
	if _, err := cs.CoreV1().Namespaces().Get(klog.NewContext(t.Context(), logger), metav1.NamespaceDefault, metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	logged := logger.GetSink().(ktesting.Underlier).GetBuffer().String()
	if strings.Contains(logged, "deprecated") {
		t.Errorf("a deprecation warning reached the log:\n%s", logged)
	}
	if !strings.Contains(logged, "PodSecurity") {
		t.Errorf("a warning that is not a deprecation was dropped:\n%s", logged)
	}
}
