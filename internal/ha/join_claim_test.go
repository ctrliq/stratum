package ha

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

func tokenRequest(t *testing.T, name, node string, conds ...certv1.RequestConditionType) *certv1.CertificateSigningRequest {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + node, Organization: []string{"system:nodes"}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	c := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certv1.CertificateSigningRequestSpec{
			SignerName: certv1.KubeAPIServerClientKubeletSignerName, Username: "system:bootstrap:abc123",
			Groups:  []string{"system:bootstrappers"},
			Request: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
		},
	}
	for _, ct := range conds {
		c.Status.Conditions = append(c.Status.Conditions, certv1.CertificateSigningRequestCondition{Type: ct})
	}
	return c
}

func nodeNameClaim(node, owner, ownerName string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: k8sutil.NodeClaimName(node), Namespace: metav1.NamespaceSystem},
		Data:       map[string]string{"nodeName": node, "csrUID": owner, "csrName": ownerName},
	}
}

func TestJoinClaimsANameNoTokenHolds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		objs  []runtime.Object
		owner string
	}{
		{"unused name", nil, k8sutil.NodeClaimJoinOwner},
		{"its own earlier join", []runtime.Object{nodeNameClaim("cp2", k8sutil.NodeClaimJoinOwner, "cp2")}, k8sutil.NodeClaimJoinOwner},
		{"a control plane that registered under it", []runtime.Object{nodeNameClaim("cp2", "node/uid", "cp2")}, "node/uid"},
		{"requests that gave no certificate for it", []runtime.Object{
			tokenRequest(t, "waiting", "cp2"), tokenRequest(t, "denied", "cp2", certv1.CertificateApproved, certv1.CertificateDenied),
			tokenRequest(t, "other", "w1", certv1.CertificateApproved)}, k8sutil.NodeClaimJoinOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(tc.objs...)
			if err := claimNodeName(t.Context(), cs, "cp2"); err != nil {
				t.Fatal(err)
			}
			claim, err := k8sutil.NodeClaim(t.Context(), cs, "cp2")
			if err != nil || claim == nil || claim.Data["csrUID"] != tc.owner {
				t.Errorf("claim = %+v, %v; want owner %q", claim, err, tc.owner)
			}
			if claim != nil && len(tc.objs) == 0 && claim.Labels[k8sutil.NodeClaimLabel] != "true" {
				t.Errorf("the claim lacks the label the operator lists claims by: %v", claim.Labels)
			}
		})
	}
}

func TestJoinRefusesANameATokenHolds(t *testing.T) {
	claimName := k8sutil.NodeClaimName("cp2")
	for _, tc := range []struct {
		name string
		objs []runtime.Object
		csr  string
	}{
		{"claimed by a certificate request", []runtime.Object{nodeNameClaim("cp2", "3b1f", "squat-cp2")}, "squat-cp2"},
		{"approved and not claimed yet", []runtime.Object{tokenRequest(t, "by-hand", "cp2", certv1.CertificateApproved)}, "by-hand"},
		{"claim without an owner", []runtime.Object{nodeNameClaim("cp2", "", "")}, ""},
		{"a request name unsafe in a command", []runtime.Object{nodeNameClaim("cp2", "3b1f", "x; reboot")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(tc.objs...)
			err := claimNodeName(t.Context(), cs, "cp2")
			if !errors.Is(err, errNameHeldByToken) {
				t.Fatalf("err = %v, want the held-name refusal", err)
			}
			for _, want := range []string{"can act as node cp2", "hostnamectl set-hostname <new-name>",
				"only if that certificate was on a machine of yours that is wiped or uninstalled",
				"stratum kubectl delete node cp2 --ignore-not-found",
				"stratum kubectl -n kube-system delete configmap " + claimName + " --ignore-not-found"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal lacks %q: %v", want, err)
				}
			}
			if got := strings.Contains(err.Error(), "stratum kubectl delete csr "+tc.csr+" --ignore-not-found"); got != (tc.csr != "") {
				t.Errorf("refusal names the request: %v, want %v: %v", got, tc.csr != "", err)
			}
			if strings.Contains(err.Error(), "reboot") {
				t.Errorf("refusal prints an unsafe request name: %v", err)
			}
		})
	}
}

// The operator can approve a token's request between the join's read and its
// create: the create then loses, and the join refuses.
func TestJoinRefusesWhenATokenTakesTheNameFirst(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if err := cs.Tracker().Add(nodeNameClaim("cp2", "3b1f", "squat-cp2")); err != nil {
			t.Error(err)
		}
		return false, nil, nil
	})
	if err := claimNodeName(t.Context(), cs, "cp2"); !errors.Is(err, errNameHeldByToken) {
		t.Fatalf("err = %v, want the held-name refusal", err)
	}
}

func TestJoinNameClaimRetriesOnlyAnAPIServerThatDoesNotAnswer(t *testing.T) {
	old := nameClaimBudget
	t.Cleanup(func() { nameClaimBudget = old })
	for _, tc := range []struct {
		name   string
		err    error
		fails  int
		budget time.Duration
		calls  int
		ok     bool
	}{
		{"answers on the second try", syscall.ECONNREFUSED, 1, time.Minute, 2, true},
		{"refuses", apierrors.NewForbidden(corev1.Resource("configmaps"), "x", errors.New("no")), 9, time.Minute, 1, false},
		{"never answers", syscall.ECONNREFUSED, 9, 100 * time.Millisecond, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nameClaimBudget = tc.budget
			calls := 0
			cs := fake.NewSimpleClientset()
			cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
				calls++
				if calls <= tc.fails {
					return true, nil, tc.err
				}
				return false, nil, nil
			})
			err := claimNodeName(t.Context(), cs, "cp2")
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v, want success %v", err, tc.ok)
			}
			if !tc.ok && (!errors.Is(err, tc.err) || !strings.Contains(err.Error(), "reserve the node name cp2")) {
				t.Errorf("err = %v, want it to name the step and carry %v", err, tc.err)
			}
			if tc.ok && calls < tc.calls || !tc.ok && calls != tc.calls {
				t.Errorf("read the claim %d times, want %d", calls, tc.calls)
			}
		})
	}
}

func TestControlPlaneJoinStopsWhenATokenHoldsItsName(t *testing.T) {
	joinFixture(t)
	r := &recordedJoin{listMembers: listedMembers(), failClaim: nameHeldError("cp9", "squat")}
	_, err := prepareControlPlaneJoin(t.Context(), freshJoinOpts(), t.TempDir(), fakeJoinEffects(r))
	if !errors.Is(err, errNameHeldByToken) || !strings.Contains(err.Error(), "nothing was added to etcd") {
		t.Fatalf("err = %v, want the held-name refusal", err)
	}
	if r.claimServer != "https://10.0.0.10:6443" || r.claimNode != r.certHost {
		t.Errorf("claimed %q through %q, want this node's name %q through the join server", r.claimNode, r.claimServer, r.certHost)
	}
	if r.addCalls != 0 || r.saved != nil || r.intentAtClaim {
		t.Errorf("refusal effects: adds=%d saved=%v intent=%v", r.addCalls, r.saved, r.intentAtClaim)
	}
	if _, err := os.Stat(joinIntentPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused join left an intent file: %v", err)
	}
}

func TestResumedJoinChecksWhoHoldsItsName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim error
		ok    bool
		says  string
	}{
		{"no token holds it", nil, true, ""},
		{"the API server does not answer", syscall.ECONNREFUSED, true, "WARN: cannot check that no join token holds this node's name"},
		{"a token holds it", nameHeldError("cp9", "squat"), false, "stratum etcdctl member remove"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			joinFixture(t)
			etcdDir := t.TempDir()
			r1 := &recordedJoin{listMembers: listedMembers(), failSaveState: errors.New("disk full"), quorumHeldErr: errors.New("unknown")}
			if _, err := prepareControlPlaneJoin(t.Context(), freshJoinOpts(), etcdDir, fakeJoinEffects(r1)); err == nil {
				t.Fatal("the first join succeeded although its state save failed")
			}
			savedOut := joinOut
			var out bytes.Buffer
			joinOut = &out
			t.Cleanup(func() { joinOut = savedOut })
			r2 := &recordedJoin{listMembers: listedMembers(), failClaim: tc.claim}
			_, err := prepareControlPlaneJoin(t.Context(), freshJoinOpts(), etcdDir, fakeJoinEffects(r2))
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v, want success %v", err, tc.ok)
			}
			if said := out.String() + errText(err); !strings.Contains(said, tc.says) {
				t.Errorf("the re-run does not say %q: %s", tc.says, said)
			}
			if tc.ok != (r2.saved != nil) || r2.addCalls != 0 {
				t.Errorf("saved=%v adds=%d", r2.saved, r2.addCalls)
			}
			if _, err := os.Stat(joinIntentPath); err != nil {
				t.Errorf("the journal of the member in etcd is gone: %v", err)
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// The production effect claims the name on the join server, with the admin
// credential: the kubeconfig's own server is not up during a join.
func TestProductionJoinClaimsTheNameThroughTheJoinServer(t *testing.T) {
	var created corev1.ConfigMap
	srv := joinServer(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost:
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
			}
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, &created); err != nil {
				t.Error(err)
			}
			created.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(created)
		case strings.HasSuffix(req.URL.Path, "/certificatesigningrequests"):
			_ = json.NewEncoder(w).Encode(certv1.CertificateSigningRequestList{
				TypeMeta: metav1.TypeMeta{APIVersion: "certificates.k8s.io/v1", Kind: "CertificateSigningRequestList"}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(apierrors.NewNotFound(corev1.Resource("configmaps"), "x").ErrStatus)
		}
	})
	if err := productionJoinEffects().claimNodeName(context.Background(), srv.URL, "cp2"); err != nil {
		t.Fatal(err)
	}
	if created.Name != k8sutil.NodeClaimName("cp2") || created.Data["csrUID"] != k8sutil.NodeClaimJoinOwner {
		t.Errorf("created %+v", created)
	}
}
