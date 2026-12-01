package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/ktesting"
)

// An apiserver deprecation warning names an API that stratum itself calls,
// which the admin running the command cannot act on. Every other warning
// still prints, even one that quotes the word, such as a PodSecurity warning
// about a container named "deprecated".
func TestStratumCommandsDropAPIDeprecationWarnings(t *testing.T) {
	dropped := []string{
		"v1 Endpoints is deprecated in v1.33+; use discovery.k8s.io/v1 EndpointSlice",
		`metadata.annotations[seccomp.security.alpha.kubernetes.io/pod]: deprecated since v1.19, non-functional in v1.25+; use the "seccompProfile" field instead`,
	}
	printed := []string{
		`would violate PodSecurity "restricted:latest": privileged (container "deprecated" must not set securityContext.privileged=true)`,
	}
	t.Cleanup(func() { rest.SetDefaultWarningHandlerWithContext(rest.WarningLogger{}) })
	root := NewRootCommand()
	root.PersistentPreRun(root, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, message := range append(dropped, printed...) {
			w.Header().Add("Warning", "299 - "+strconv.Quote(message))
		}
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
	for _, message := range dropped {
		if strings.Contains(logged, message) {
			t.Errorf("a deprecation warning reached the log: %s", message)
		}
	}
	for _, message := range printed {
		if !strings.Contains(logged, message) {
			t.Errorf("a warning that is not a deprecation was dropped: %s\nlogged:\n%s", message, logged)
		}
	}
}
