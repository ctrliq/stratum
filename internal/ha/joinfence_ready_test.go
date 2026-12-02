package ha

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

const kubernetesEndpointSlicePath = "/apis/discovery.k8s.io/v1/namespaces/default/endpointslices/kubernetes"

// kubernetesEndpointSlice is the EndpointSlice the apiserver publishes for the
// kubernetes Service: one https port shared by every apiserver's address.
func kubernetesEndpointSlice(port int32, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		TypeMeta:    metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSlice"},
		ObjectMeta:  metav1.ObjectMeta{Name: "kubernetes", Namespace: metav1.NamespaceDefault},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   endpoints,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To(port), Protocol: ptr.To(corev1.ProtocolTCP)}},
	}
}

// The apiservers come from the kubernetes EndpointSlice, never the core/v1
// Endpoints, whose every read makes the apiserver send a deprecation warning
// that client-go prints. One that is not ready is still probed: the grant
// waits for every apiserver the Service publishes.
func TestJoinFenceProbesEveryAPIServerTheKubernetesEndpointSlicePublishes(t *testing.T) {
	cs := fake.NewClientset(kubernetesEndpointSlice(6443,
		discoveryv1.Endpoint{Addresses: []string{"192.0.2.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}},
		discoveryv1.Endpoint{Addresses: []string{"192.0.2.2"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}},
	))
	got, err := joinFenceAPIServers(t.Context(), cs)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://192.0.2.1:6443", "https://192.0.2.2:6443"}; !slices.Equal(got, want) {
		t.Fatalf("probe targets = %v, want %v", got, want)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Resource == "endpoints" {
			t.Fatalf("read the deprecated core/v1 Endpoints: %v", action)
		}
	}
}

func TestJoinFenceRefusesAnEndpointSliceWithoutAnHTTPSPort(t *testing.T) {
	slice := kubernetesEndpointSlice(6443, discoveryv1.Endpoint{Addresses: []string{"192.0.2.1"}})
	slice.Ports = []discoveryv1.EndpointPort{{Port: ptr.To[int32](6443)}}
	if got, err := joinFenceAPIServers(t.Context(), fake.NewClientset(slice)); err == nil {
		t.Fatalf("probe targets = %v from a slice with no https port; want an error", got)
	}
}

// API servers see admission policy updates independently. A successful write
// to storage must not allow the Role before even the slowest server enforces it.
func TestCertsReaderWaitsForAdmissionOnEveryAPIServer(t *testing.T) {
	var mu sync.Mutex
	probes := [2]map[string]int{{}, {}}
	var endpoints []discoveryv1.Endpoint
	roleWritten := false
	handler := func(index int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case kubernetesEndpointSlicePath:
				_ = json.NewEncoder(w).Encode(kubernetesEndpointSlice(6443, endpoints...))
			case "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases":
				groups := r.Header.Values("Impersonate-Group")
				group := ""
				for _, candidate := range groups {
					if candidate != "system:masters" {
						group = candidate
					}
				}
				probes[index][group]++
				if r.URL.Query().Get("dryRun") != "All" || r.Header.Get("Impersonate-User") == "" || len(r.Header.Values("Impersonate-Group")) != 2 {
					t.Errorf("probe lacks dry-run or impersonation: %s headers=%v", r.URL, r.Header)
				}
				var lease coordinationv1.Lease
				if err := json.NewDecoder(r.Body).Decode(&lease); err != nil {
					t.Error(err)
				}
				if len(lease.Finalizers) == 0 {
					t.Error("probe does not exercise the latest policy's metadata restriction")
				}
				if probes[index][group] < index+2 {
					_ = json.NewEncoder(w).Encode(lease)
					return
				}
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 422, Reason: metav1.StatusReasonInvalid, Message: fmt.Sprintf("ValidatingAdmissionPolicy '%s' with binding '%s' denied request: a control-plane join token may not set finalizers on a maintenance lease", k8sutil.JoinFencePolicy, k8sutil.JoinFencePolicy)})
			case "/apis/rbac.authorization.k8s.io/v1/namespaces/kube-system/roles":
				roleWritten = true
				for _, group := range []string{k8sutil.ControlPlaneBootstrapGroup, k8sutil.BootstrapGroup} {
					if probes[0][group] < 2 || probes[1][group] < 3 {
						t.Errorf("lease rights enabled before enforcement for %s on both servers: probes=%v", group, probes)
					}
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_ = json.NewEncoder(w).Encode(body)
			default:
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_ = json.NewEncoder(w).Encode(body)
			}
		}
	}
	// Apiservers share one port at their own addresses, and the slice carries
	// one port for all of them. Each test server is published at a TEST-NET
	// address on that port, and the client's dialer routes it to the server.
	var first *httptest.Server
	listeners := map[string]string{}
	for i := 0; i < 2; i++ {
		srv := httptest.NewTLSServer(handler(i))
		t.Cleanup(srv.Close)
		if i == 0 {
			first = srv
		}
		address := fmt.Sprintf("192.0.2.%d", i+1)
		listeners[net.JoinHostPort(address, "6443")] = srv.Listener.Addr().String()
		endpoints = append(endpoints, discoveryv1.Endpoint{Addresses: []string{address}})
	}
	var dialer net.Dialer
	cs, err := kubernetes.NewForConfig(&rest.Config{
		Host: first.URL,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if listener, ok := listeners[address]; ok {
				address = listener
			}
			return dialer.DialContext(ctx, network, address)
		},
		// httptest's certificate names example.com, not the TEST-NET addresses.
		TLSClientConfig: rest.TLSClientConfig{ServerName: "example.com", CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: first.Certificate().Raw})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := GrantCertsReader(t.Context(), cs); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !roleWritten {
		t.Fatal("no Role was granted after enforcement")
	}
}

func TestCertsReaderRefusesUnverifiedAdmissionBeforeGrant(t *testing.T) {
	cs := uploadFixture(t)
	refusal := fmt.Errorf("one API server still admits unrestricted leases")
	awaitJoinFenceEnforcement = func(context.Context, kubernetes.Interface) error { return refusal }
	if err := GrantCertsReader(t.Context(), cs); !errors.Is(err, refusal) {
		t.Fatalf("grant=%v; want admission refusal", err)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Group == "rbac.authorization.k8s.io" {
			t.Fatalf("RBAC changed before admission enforcement: %v", action)
		}
	}
}

func TestCertsReaderDoesNotMistakeOtherProbeResultsForEnforcement(t *testing.T) {
	for _, message := range []string{"", "RBAC forbids this user", "ValidatingAdmissionPolicy 'other-policy' denied request: a control-plane join token may not set finalizers on a maintenance lease", "ValidatingAdmissionPolicy '" + k8sutil.JoinFencePolicy + "' denied request: may only create maintenance leases"} {
		t.Run(message, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var srv *httptest.Server
			var calls int
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case kubernetesEndpointSlicePath:
					u, _ := url.Parse(srv.URL)
					host, port, _ := net.SplitHostPort(u.Host)
					p, _ := strconv.Atoi(port)
					_ = json.NewEncoder(w).Encode(kubernetesEndpointSlice(int32(p), discoveryv1.Endpoint{Addresses: []string{host}}))
				case "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases":
					calls++
					if calls == 2 {
						cancel()
					}
					if message != "" {
						w.WriteHeader(http.StatusForbidden)
						_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Code: 403, Reason: metav1.StatusReasonForbidden, Message: message})
						return
					}
					var body coordinationv1.Lease
					_ = json.NewDecoder(r.Body).Decode(&body)
					_ = json.NewEncoder(w).Encode(body)
				default:
					if strings.HasPrefix(r.URL.Path, "/apis/rbac.authorization.k8s.io/") {
						t.Error("lease permissions granted without proof of the current admission policy")
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					_ = json.NewEncoder(w).Encode(body)
				}
			}))
			t.Cleanup(srv.Close)
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})}})
			if err != nil {
				t.Fatal(err)
			}
			if err := GrantCertsReader(ctx, cs); !errors.Is(err, context.Canceled) {
				t.Fatalf("grant=%v; want refusal after canceled probes", err)
			}
		})
	}
}
