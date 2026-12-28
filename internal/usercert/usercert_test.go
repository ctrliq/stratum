package usercert

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/pki"
)

// pki.GenerateCA stamps the real clock, so the fixed time must sit after it.
var now = time.Now().UTC().Truncate(time.Second)

type fixture struct {
	cs      *fake.Clientset
	ca      *pki.CA
	d       Deps
	dir     string
	sign    func(req *x509.CertificateRequest, seconds int32) *x509.Certificate
	signErr error
	signPub any
	signed  func(f *fixture)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ca, err := pki.GenerateCA("test-root", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{cs: fake.NewClientset(), ca: ca, dir: t.TempDir()}
	f.sign = func(req *x509.CertificateRequest, seconds int32) *x509.Certificate {
		at := f.d.Now()
		return &x509.Certificate{
			Subject: req.Subject, NotBefore: at.Add(-5 * time.Minute), NotAfter: at.Add(time.Duration(seconds) * time.Second),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
		}
	}
	// The fake ignores field selectors; csr.WaitForCertificate selects by metadata.name.
	f.cs.PrependReactor("list", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sel := a.(k8stesting.ListActionImpl).ListOptions.FieldSelector
		name, ok := strings.CutPrefix(sel, "metadata.name=")
		if !ok {
			return false, nil, nil
		}
		o, err := f.cs.Tracker().Get(certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests"), "", name)
		l := &certificatesv1.CertificateSigningRequestList{}
		if err == nil {
			l.Items = append(l.Items, *o.(*certificatesv1.CertificateSigningRequest))
		}
		return true, l, nil
	})
	f.cs.PrependReactor("update", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "approval" {
			return false, nil, nil
		}
		c := a.(k8stesting.UpdateAction).GetObject().(*certificatesv1.CertificateSigningRequest).DeepCopy()
		if f.signErr != nil {
			return true, nil, f.signErr
		}
		blk, _ := pem.Decode(c.Spec.Request)
		req, err := x509.ParseCertificateRequest(blk.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		pub := req.PublicKey
		if f.signPub != nil {
			pub = f.signPub
		}
		c.Status.Certificate = issueFrom(t, ca, f.sign(req, *c.Spec.ExpirationSeconds), pub)
		if err := f.cs.Tracker().Update(certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests"), c, ""); err != nil {
			t.Fatal(err)
		}
		if f.signed != nil {
			f.signed(f)
		}
		return true, c, nil
	})
	serving := mustParse(t, issueFrom(t, ca, &x509.Certificate{
		Subject: pkix.Name{CommonName: "kube-apiserver"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		DNSNames: []string{"cp1"}, IPAddresses: []net.IP{net.ParseIP("10.0.0.1"), net.ParseIP("10.0.0.100")},
	}, ca.Key.Public()))
	f.d = Deps{
		Client:             f.cs,
		EtcdAcceptsRoot:    func(context.Context) ([]string, error) { return nil, nil },
		RotationInProgress: func(context.Context) (string, error) { return "", nil },
		Fence:              func() (*k8sutil.MaintenanceLease, error) { return k8sutil.MaintenanceFence(f.cs) },
		Trust: func() ([]byte, error) {
			return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert.Raw}), nil
		},
		ServingCert: func() (*x509.Certificate, error) { return serving, nil },
		Now:         func() time.Time { return now },
		Wait:        5 * time.Second,
	}
	return f
}

func issueFrom(t *testing.T, ca *pki.CA, tmpl *x509.Certificate, pub any) []byte {
	t.Helper()
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func mustParse(t *testing.T, p []byte) *x509.Certificate {
	t.Helper()
	c, err := parseCert(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fixture) req(name string, groups ...string) Request {
	return Request{Name: name, Groups: groups, TTL: 24 * time.Hour, Server: "https://10.0.0.100:6443",
		Out: filepath.Join(f.dir, name+".kubeconfig"), IssuedBy: "ops"}
}

func (f *fixture) csrs(t *testing.T) []certificatesv1.CertificateSigningRequest {
	t.Helper()
	l, err := f.cs.CertificatesV1().CertificateSigningRequests().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func (f *fixture) records(t *testing.T) []corev1.ConfigMap {
	t.Helper()
	l, err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{LabelSelector: RecordLabel + "=true"})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func TestIssueWritesARecordAndKubeconfig(t *testing.T) {
	f := newFixture(t)
	r := f.req("alice", "ops-team")
	got, err := Issue(t.Context(), f.d, r)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(r.Out)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("kubeconfig mode = %o, want 600", fi.Mode().Perm())
	}
	cfg, err := clientcmd.LoadFromFile(r.Out)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentContext != "alice@stratum" || cfg.Contexts["alice@stratum"].AuthInfo != "alice" ||
		cfg.Clusters["stratum"].Server != "https://10.0.0.100:6443" {
		t.Errorf("kubeconfig context %q, contexts %v, server %q", cfg.CurrentContext, cfg.Contexts, cfg.Clusters["stratum"].Server)
	}
	trust, _ := f.d.Trust()
	if string(cfg.Clusters["stratum"].CertificateAuthorityData) != string(trust) {
		t.Error("kubeconfig CA is not the cluster bundle")
	}
	cert := mustParse(t, cfg.AuthInfos["alice"].ClientCertificateData)
	if cert.Subject.CommonName != "alice" || !slices.Equal(cert.Subject.Organization, []string{"ops-team"}) {
		t.Errorf("certificate subject = %v", cert.Subject)
	}
	if !cert.NotAfter.Equal(now.Add(24*time.Hour)) || !got.NotAfter.Equal(cert.NotAfter) {
		t.Errorf("NotAfter = %v (reported %v), want %v", cert.NotAfter, got.NotAfter, now.Add(24*time.Hour))
	}
	csrs := f.csrs(t)
	if len(csrs) != 1 || csrs[0].Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName ||
		*csrs[0].Spec.ExpirationSeconds != 86400 || csrs[0].Status.Conditions[0].Reason != ApproveReason {
		t.Errorf("certificate requests = %+v", csrs)
	}
	recs := f.records(t)
	if len(recs) != 1 || recs[0].Name != got.Record || recs[0].Name != RecordName(cert) ||
		recs[0].Data["certificate"] != string(cfg.AuthInfos["alice"].ClientCertificateData) || recs[0].Data["issuedBy"] != "ops" {
		t.Errorf("records = %+v, want one %s holding the certificate", recs, got.Record)
	}
}

func TestIssueRefusesBeforeCreatingARequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture, r *Request)
		want  string
	}{
		{"no name", func(f *fixture, r *Request) { r.Name = "" }, "needs a name"},
		{"system name", func(f *fixture, r *Request) { r.Name = "system:node:x" }, "reserved"},
		{"stratum leaf name", func(f *fixture, r *Request) { r.Name = "admin" }, "reserved"},
		{"comma in name", func(f *fixture, r *Request) { r.Name = "a,b" }, "comma"},
		{"reserved group", func(f *fixture, r *Request) { r.Groups = []string{"system:masters"} }, "reserved"},
		{"stratum group", func(f *fixture, r *Request) { r.Groups = []string{"stratum:cluster-admins"} }, "reserved"},
		{"comma in group", func(f *fixture, r *Request) { r.Groups = []string{"a,b"} }, "comma"},
		{"group twice", func(f *fixture, r *Request) { r.Groups = []string{"g", "g"} }, "named twice"},
		{"empty group", func(f *fixture, r *Request) { r.Groups = []string{""} }, "empty"},
		{"relative out", func(f *fixture, r *Request) { r.Out = "alice.kubeconfig" }, "not an absolute path"},
		{"existing out", func(f *fixture, r *Request) { os.WriteFile(r.Out, nil, 0o600) }, "already exists"},
		{"symlink out", func(f *fixture, r *Request) { os.Symlink("/nonexistent", r.Out) }, "already exists"},
		{"missing parent", func(f *fixture, r *Request) { r.Out = filepath.Join(f.dir, "no", "x") }, "does not exist"},
		{"http server", func(f *fixture, r *Request) { r.Server = "http://10.0.0.1:6443" }, "not an https URL"},
		{"server not in SANs", func(f *fixture, r *Request) { r.Server = "https://lb.example:6443" }, "names cp1, 10.0.0.1, 10.0.0.100"},
		{"maintenance lease held", func(f *fixture, r *Request) {
			held, err := k8sutil.MaintenanceFenceAs(f.cs, "rotate-ca-run")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(held.Release)
		}, "take the cluster maintenance lease"},
		{"rotation", func(f *fixture, r *Request) {
			f.d.RotationInProgress = func(context.Context) (string, error) { return "this node is in phase trust-new", nil }
		}, "CA rotation is in progress (this node is in phase trust-new)"},
		{"etcd trusts root", func(f *fixture, r *Request) {
			f.d.EtcdAcceptsRoot = func(context.Context) ([]string, error) { return []string{"cp2 (trust-both)"}, nil }
		}, "etcd on cp2 (trust-both) may accept any certificate the cluster root signs, so a user certificate could read and write etcd directly. Migrate etcd to its own CA first: `sudo /usr/local/bin/stratum certs migrate-etcd-ca --cluster --yes`"},
		{"etcd unknown", func(f *fixture, r *Request) {
			f.d.EtcdAcceptsRoot = func(context.Context) ([]string, error) { return nil, errors.New("cp3 unreachable") }
		}, "check that etcd refuses root-signed client certificates: cp3 unreachable"},
		{"ttl too short", func(f *fixture, r *Request) { r.TTL = 9 * time.Minute }, "--ttl 9m0s is outside 10m0s to 720h0m0s"},
		{"ttl over default", func(f *fixture, r *Request) { r.TTL = 721 * time.Hour }, "--ttl 721h0m0s is outside 10m0s to 720h0m0s"},
		{"ttl over ConfigMap", func(f *fixture, r *Request) { setMax(t, f, "3600"); r.TTL = 2 * time.Hour }, "outside 10m0s to 1h0m0s"},
		{"ttl over a year under a longer ConfigMap", func(f *fixture, r *Request) { setMax(t, f, "2147483647"); r.TTL = 8761 * time.Hour }, "--ttl 8761h0m0s is longer than 8760h0m0s"},
		{"bad ConfigMap", func(f *fixture, r *Request) { setMax(t, f, "30d") }, `maxExpirationSeconds is "30d"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			r := f.req("alice", "ops-team")
			tc.setup(f, &r)
			_, err := Issue(t.Context(), f.d, r)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Issue = %v, want %q", err, tc.want)
			}
			if n := len(f.csrs(t)); n != 0 {
				t.Errorf("%d certificate requests created, want none", n)
			}
			if n := len(f.records(t)); n != 0 {
				t.Errorf("%d records written, want none", n)
			}
		})
	}
}

func setMax(t *testing.T, f *fixture, v string) {
	t.Helper()
	_, err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: k8sutil.UserCertConfigMap, Namespace: metav1.NamespaceSystem},
		Data:       map[string]string{k8sutil.UserCertMaxKey: v},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIssueChecksSharedGroups(t *testing.T) {
	f := newFixture(t)
	if _, err := Issue(t.Context(), f.d, f.req("alice", "ops", "dev")); err != nil {
		t.Fatal(err)
	}
	_, err := Issue(t.Context(), f.d, f.req("bob", "dev"))
	if err == nil || !strings.Contains(err.Error(), `the group "dev" is also on alice's certificate`) {
		t.Fatalf("bob in alice's group: %v, want a refusal", err)
	}
	r := f.req("alice", "dev")
	r.Out = filepath.Join(f.dir, "alice-2.kubeconfig")
	if _, err := Issue(t.Context(), f.d, r); err != nil {
		t.Errorf("reissuing alice in her own group: %v", err)
	}
	r = f.req("bob", "dev")
	r.AllowSharedGroup = true
	got, err := Issue(t.Context(), f.d, r)
	want := []string{`the group "dev" is also on alice's certificate, so removing one person's access by group would remove both`}
	if err != nil || !slices.Equal(got.Warnings, want) {
		t.Fatalf("bob with --allow-shared-group: %v, warnings %q; want %q once for alice's two certificates", err, got.Warnings, want)
	}
	f.d.Now = func() time.Time { return now.Add(48 * time.Hour) }
	if _, err := Issue(t.Context(), f.d, f.req("carol", "dev")); err != nil {
		t.Errorf("carol in a group only expired certificates carry: %v", err)
	}
}

func TestIssuePrunesLongExpiredRecords(t *testing.T) {
	f := newFixture(t)
	if _, err := Issue(t.Context(), f.d, f.req("alice")); err != nil {
		t.Fatal(err)
	}
	f.d.Now = func() time.Time { return now.Add(24*time.Hour + PruneAfter - time.Minute) }
	if _, err := Issue(t.Context(), f.d, f.req("bob")); err != nil {
		t.Fatal(err)
	}
	if n := len(f.records(t)); n != 2 {
		t.Fatalf("records just inside the prune age = %d, want 2", n)
	}
	f.d.Now = func() time.Time { return now.Add(24*time.Hour + PruneAfter + time.Minute) }
	if _, err := Issue(t.Context(), f.d, f.req("carol")); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, cm := range f.records(t) {
		names = append(names, mustParse(t, []byte(cm.Data["certificate"])).Subject.CommonName)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"bob", "carol"}) {
		t.Errorf("records after pruning = %v, want bob and carol", names)
	}
}

func TestIssueDeletesARequestItCannotUse(t *testing.T) {
	other, err := pki.GenerateCA("other-root", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		want  string
	}{
		{"wrong name", func(f *fixture) {
			sign := f.sign
			f.sign = func(r *x509.CertificateRequest, s int32) *x509.Certificate {
				c := sign(r, s)
				c.Subject.CommonName = "mallory"
				return c
			}
		}, `names "mallory"`},
		{"too long", func(f *fixture) {
			sign := f.sign
			f.sign = func(r *x509.CertificateRequest, s int32) *x509.Certificate {
				c := sign(r, s)
				c.NotAfter = c.NotAfter.Add(time.Hour)
				return c
			}
		}, "longer than the requested 24h0m0s"},
		{"foreign CA", func(f *fixture) { f.ca.Cert, f.ca.Key = other.Cert, other.Key }, "does not chain to the cluster CA"},
		{"approval refused", func(f *fixture) { f.signErr = errors.New("forbidden") }, "approve: forbidden"},
		{"groups changed", func(f *fixture) {
			sign := f.sign
			f.sign = func(r *x509.CertificateRequest, s int32) *x509.Certificate {
				c := sign(r, s)
				c.Subject.Organization = []string{"system:masters"}
				return c
			}
		}, `names "alice" in [system:masters], not "alice" in []`},
		{"another key", func(f *fixture) { f.signPub = other.Key.Public() }, "not for the key this command generated"},
		{"not valid yet", func(f *fixture) {
			sign := f.sign
			f.sign = func(r *x509.CertificateRequest, s int32) *x509.Certificate {
				c := sign(r, s)
				c.NotBefore = f.d.Now().Add(10 * time.Minute)
				return c
			}
		}, "is not valid until " + now.Add(10*time.Minute).Format(time.RFC3339) + " and this node's clock reads " + now.Format(time.RFC3339)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			trust, _ := f.d.Trust()
			f.d.Trust = func() ([]byte, error) { return trust, nil }
			tc.setup(f)
			r := f.req("alice")
			_, err := Issue(t.Context(), f.d, r)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "(the request was deleted)") {
				t.Fatalf("Issue = %v, want %q and the request deleted", err, tc.want)
			}
			if n := len(f.csrs(t)); n != 0 {
				t.Errorf("%d certificate requests left, want none", n)
			}
			if _, err := os.Lstat(r.Out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("kubeconfig written: %v", err)
			}
			if n := len(f.records(t)); n != 0 {
				t.Errorf("%d records written, want none", n)
			}
		})
	}
}

func TestIssueDeletesTheRequestWhenInterrupted(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.cs.PrependReactor("create", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})
	_, err := Issue(ctx, f.d, f.req("alice"))
	if err == nil || !strings.Contains(err.Error(), "(the request was deleted)") {
		t.Fatalf("interrupted Issue = %v, want the request deleted", err)
	}
	if n := len(f.csrs(t)); n != 0 {
		t.Errorf("%d certificate requests left, want none", n)
	}
}

func TestIssueStopsWhenInterruptedWhileRecording(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		return false, nil, nil
	})
	r := f.req("alice")
	_, err := Issue(ctx, f.d, r)
	if !errors.Is(err, context.Canceled) ||
		!strings.Contains(err.Error(), "no kubeconfig was written (its record was deleted) (the request was deleted)") {
		t.Fatalf("interrupted Issue = %v, want it stopped with the record and the request deleted", err)
	}
	if _, err := os.Lstat(r.Out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kubeconfig written: %v", err)
	}
	cms, err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{LabelSelector: RecordLabel})
	if err != nil || len(cms.Items) != 0 {
		t.Errorf("records = %+v, %v; want none", cms.Items, err)
	}
	if n := len(f.csrs(t)); n != 0 {
		t.Errorf("%d certificate requests left, want none", n)
	}
}

func TestIssueDeletesARequestWhoseCreateAnswerWasLost(t *testing.T) {
	csrs := certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests")
	for _, tc := range []struct {
		name             string
		stored, getFails bool
		want             string
		left             int
	}{
		{"stored", true, false, "connection reset (the request was deleted)", 0},
		{"not stored", false, false, "connection reset (no request was stored)", 0},
		{"stored and unreadable", true, true, " may have been stored, and a pending request blocks CA rotation finalize; " +
			"check for it and delete it: `sudo /usr/local/bin/stratum kubectl delete csr " + requestPrefix, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.cs.PrependReactor("create", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if tc.stored {
					if err := f.cs.Tracker().Create(csrs, a.(k8stesting.CreateAction).GetObject(), ""); err != nil {
						t.Fatal(err)
					}
				}
				return true, nil, errors.New("connection reset")
			})
			if tc.getFails {
				f.cs.PrependReactor("get", "certificatesigningrequests", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("apiserver down")
				})
			}
			r := f.req("alice")
			_, err := Issue(t.Context(), f.d, r)
			if err == nil || !strings.Contains(err.Error(), "create the certificate request: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Issue = %v, want the create failure and %q", err, tc.want)
			}
			l := f.csrs(t)
			if len(l) != tc.left {
				t.Errorf("%d certificate requests left, want %d", len(l), tc.left)
			}
			if tc.left == 1 && !strings.Contains(err.Error(), "delete csr "+l[0].Name+"`") {
				t.Errorf("Issue = %v, want it to name the stored request %s", err, l[0].Name)
			}
			if _, err := os.Lstat(r.Out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("kubeconfig written: %v", err)
			}
		})
	}
}

func TestIssueLeavesAnotherRequestFoundUnderItsNameAfterAFailedCreate(t *testing.T) {
	f := newFixture(t)
	csrs := certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests")
	f.cs.PrependReactor("create", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		c := a.(k8stesting.CreateAction).GetObject().(*certificatesv1.CertificateSigningRequest).DeepCopy()
		c.Spec.Request = []byte("someone else's")
		if err := f.cs.Tracker().Create(csrs, c, ""); err != nil {
			t.Fatal(err)
		}
		return true, nil, errors.New("connection reset")
	})
	_, err := Issue(t.Context(), f.d, f.req("alice"))
	if err == nil || !strings.Contains(err.Error(), "connection reset (the request now under that name is another's; it was left alone)") {
		t.Fatalf("Issue = %v, want the other request left alone", err)
	}
	if n := len(f.csrs(t)); n != 1 {
		t.Errorf("%d certificate requests left, want the other one kept", n)
	}
}

func TestIssueRefusesARequestReplacedUnderItsName(t *testing.T) {
	f := newFixture(t)
	csrs := certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests")
	f.cs.PrependReactor("get", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		o, err := f.cs.Tracker().Get(csrs, "", a.(k8stesting.GetAction).GetName())
		if err != nil {
			return true, nil, err
		}
		c := o.(*certificatesv1.CertificateSigningRequest).DeepCopy()
		c.UID = "someone-else"
		return true, c, nil
	})
	var deleteUID *types.UID
	f.cs.PrependReactor("delete", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.DeleteActionImpl).DeleteOptions.Preconditions
		if p != nil {
			deleteUID = p.UID
		}
		if p == nil || p.UID == nil || *p.UID != "someone-else" {
			return true, nil, apierrors.NewConflict(csrs.GroupResource(), a.(k8stesting.DeleteAction).GetName(), errors.New("UID mismatch"))
		}
		return false, nil, nil
	})
	_, err := Issue(t.Context(), f.d, f.req("alice"))
	if err == nil || !strings.Contains(err.Error(), "replaced by another of the same name (UID someone-else, not ); refusing to approve it") ||
		!strings.Contains(err.Error(), "(the request now under that name is another's; it was left alone)") {
		t.Fatalf("Issue = %v, want a refusal that leaves the other request alone", err)
	}
	if deleteUID == nil || *deleteUID != "" {
		t.Errorf("delete precondition UID = %v, want the created request's UID", deleteUID)
	}
	l := f.csrs(t)
	if len(l) != 1 || len(l[0].Status.Conditions) != 0 {
		t.Errorf("requests = %+v, want the one request left unapproved", l)
	}
}

func TestIssueWritesNoKubeconfigWhenTheRecordFails(t *testing.T) {
	f := newFixture(t)
	f.cs.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("quota exceeded")
	})
	r := f.req("alice")
	_, err := Issue(t.Context(), f.d, r)
	if err == nil || !strings.Contains(err.Error(), "quota exceeded; no kubeconfig was written (its record was deleted) (the request was deleted)") ||
		!strings.Contains(err.Error(), "record certificate ") {
		t.Fatalf("Issue = %v, want the record failure named and the request deleted", err)
	}
	if _, err := os.Lstat(r.Out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kubeconfig written: %v", err)
	}
	if n := len(f.csrs(t)); n != 0 {
		t.Errorf("%d certificate requests left, want none", n)
	}
}

func TestIssueWritesNoKubeconfigWhenTheMaintenanceLeaseIsLost(t *testing.T) {
	f := newFixture(t)
	// The hook runs inside a reactor, which holds the fake client's lock: go through the tracker.
	f.signed = func(f *fixture) {
		gvr := coordinationv1.SchemeGroupVersion.WithResource("leases")
		o, err := f.cs.Tracker().Get(gvr, metav1.NamespaceSystem, "stratum-cluster-maintenance")
		if err != nil {
			t.Fatal(err)
		}
		l := o.(*coordinationv1.Lease).DeepCopy()
		other := "rotate-ca-run"
		l.Spec.HolderIdentity = &other
		if err := f.cs.Tracker().Update(gvr, l, metav1.NamespaceSystem); err != nil {
			t.Fatal(err)
		}
	}
	r := f.req("alice")
	_, err := Issue(t.Context(), f.d, r)
	if err == nil || !strings.Contains(err.Error(), "lost the cluster maintenance lease") ||
		!strings.Contains(err.Error(), "no kubeconfig was written (its record was deleted) (the request was deleted)") {
		t.Fatalf("Issue = %v, want the lost lease named and the record and request deleted", err)
	}
	if _, err := os.Lstat(r.Out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kubeconfig written: %v", err)
	}
	if n := len(f.records(t)); n != 0 {
		t.Errorf("%d records left, want none", n)
	}
	if n := len(f.csrs(t)); n != 0 {
		t.Errorf("%d certificate requests left, want none", n)
	}
}

func TestIssueReleasesTheMaintenanceLease(t *testing.T) {
	f := newFixture(t)
	if _, err := Issue(t.Context(), f.d, f.req("alice")); err != nil {
		t.Fatal(err)
	}
	next, err := k8sutil.MaintenanceFenceAs(f.cs, "rotate-ca-run")
	if err != nil {
		t.Fatalf("the maintenance lease is still held after Issue: %v", err)
	}
	next.Release()
}

func TestIssueDeletesARecordWhoseCreateAnswerWasLost(t *testing.T) {
	f := newFixture(t)
	lose := true
	f.cs.PrependReactor("create", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if !lose {
			return false, nil, nil
		}
		if err := f.cs.Tracker().Add(a.(k8stesting.CreateAction).GetObject()); err != nil {
			t.Fatal(err)
		}
		return true, nil, errors.New("connection reset")
	})
	r := f.req("alice", "dev")
	_, err := Issue(t.Context(), f.d, r)
	if err == nil || !strings.Contains(err.Error(), "connection reset; no kubeconfig was written (its record was deleted) (the request was deleted)") {
		t.Fatalf("Issue = %v, want the record and the request deleted", err)
	}
	cms, err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{LabelSelector: RecordLabel})
	if err != nil || len(cms.Items) != 0 {
		t.Errorf("records = %+v, %v; want none", cms.Items, err)
	}
	if n := len(f.csrs(t)); n != 0 {
		t.Errorf("%d certificate requests left, want none", n)
	}
	lose = false
	if _, err := Issue(t.Context(), f.d, f.req("bob", "dev")); err != nil {
		t.Errorf("bob in the group of a certificate nobody holds: %v", err)
	}
}

func TestIssueKeepsAFileCreatedAtItsPathMeanwhile(t *testing.T) {
	f := newFixture(t)
	r := f.req("alice")
	f.signed = func(*fixture) {
		if err := os.WriteFile(r.Out, []byte("someone else's"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Issue(t.Context(), f.d, r)
	if err == nil || !strings.Contains(err.Error(), "file exists (its record was deleted) (the request was deleted)") {
		t.Fatalf("Issue = %v, want the clash named and both cleaned up", err)
	}
	if b, _ := os.ReadFile(r.Out); string(b) != "someone else's" {
		t.Errorf("%s = %q, want it untouched", r.Out, b)
	}
	if n, m := len(f.csrs(t)), len(f.records(t)); n != 0 || m != 0 {
		t.Errorf("%d requests and %d records left, want none", n, m)
	}
}

func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestIssueCleansUpAFailedKubeconfigWrite(t *testing.T) {
	boom := errors.New("boom")
	syncFails := func(path string, b []byte, perm os.FileMode) (os.FileInfo, error) {
		fi, err := atomicfile.CreateExclusive(path, b, perm)
		if err != nil {
			t.Fatal(err)
		}
		return fi, errors.New("dir sync failed")
	}
	for _, tc := range []struct {
		name       string
		create     func(string, []byte, os.FileMode) (os.FileInfo, error)
		remove     func(string) error
		syncDir    func(string) error
		want       string
		fileLeft   bool
		recordLeft bool
	}{
		{name: "a write that creates nothing", create: func(string, []byte, os.FileMode) (os.FileInfo, error) { return nil, boom },
			want: "boom (its record was deleted) (the request was deleted)"},
		{name: "a created file it removes", create: syncFails,
			want: "dir sync failed (the kubeconfig was removed) (its record was deleted) (the request was deleted)"},
		{name: "a created file it cannot remove", create: syncFails, remove: func(string) error { return boom }, fileLeft: true, recordLeft: true,
			want: "dir sync failed (the kubeconfig could NOT be removed (boom): delete "},
		{name: "a removal it cannot make durable", create: syncFails, syncDir: func(string) error { return boom }, recordLeft: true,
			want: "dir sync failed (the kubeconfig was removed, but the removal could not be made durable (boom): check that "},
		{name: "a stray temporary copy", recordLeft: true,
			create: func(string, []byte, os.FileMode) (os.FileInfo, error) {
				return nil, fmt.Errorf("/tmp/.x.tmp-1: %w (boom)", atomicfile.ErrStrayCopy)
			},
			want: "(boom) (the temporary file named above holds the key: delete it); the record kube-system/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			swap(t, &createKubeconfig, tc.create)
			if tc.remove != nil {
				swap(t, &removeKubeconfig, tc.remove)
			}
			if tc.syncDir != nil {
				swap(t, &syncOutDir, tc.syncDir)
			}
			r := f.req("alice")
			_, err := Issue(t.Context(), f.d, r)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Issue = %v, want it to contain %q", err, tc.want)
			}
			if recs := f.records(t); tc.recordLeft && len(recs) == 1 && !strings.Contains(err.Error(),
				"was kept so list-users still shows the certificate: once no copy of the key is left, run "+
					"`sudo /usr/local/bin/stratum kubectl -n kube-system delete configmap "+recs[0].Name+"` (the request was deleted)") {
				t.Errorf("Issue = %v, want the kept record and its delete command", err)
			}
			if _, err := os.Lstat(r.Out); (err == nil) != tc.fileLeft {
				t.Errorf("kubeconfig left = %v, want %v", err == nil, tc.fileLeft)
			}
			if m := len(f.records(t)); (m == 1) != tc.recordLeft {
				t.Errorf("%d records left, want record kept = %v", m, tc.recordLeft)
			}
			if n := len(f.csrs(t)); n != 0 {
				t.Errorf("%d requests left, want none", n)
			}
		})
	}
}

func TestIssueKeepsTheRecordWhenItsKubeconfigWasMovedAway(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replaced bool
		want     string
	}{
		{"and replaced", true, "is not the one this command wrote, so it was left in place; if the kubeconfig was moved, a copy of the key remains); the record kube-system/"},
		{"and nothing is there", false, "; if it was moved, a copy of the key remains); the record kube-system/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			r := f.req("alice")
			swap(t, &createKubeconfig, func(path string, b []byte, perm os.FileMode) (os.FileInfo, error) {
				fi, err := atomicfile.CreateExclusive(path, b, perm)
				if err != nil {
					t.Fatal(err)
				}
				// A rename keeps the written inode alive, so the replacement cannot reuse its number.
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
				if tc.replaced {
					if err := os.WriteFile(path, []byte("someone else's"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return fi, errors.New("dir sync failed")
			})
			_, err := Issue(t.Context(), f.d, r)
			recs := f.records(t)
			if len(recs) != 1 {
				t.Fatalf("Issue = %v with %d records left, want the record kept: the key is still at %s.moved", err, len(recs), r.Out)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "delete configmap "+recs[0].Name+"` (the request was deleted)") {
				t.Fatalf("Issue = %v, want %q and the record's delete command", err, tc.want)
			}
			if b, _ := os.ReadFile(r.Out); tc.replaced && string(b) != "someone else's" {
				t.Errorf("%s = %q, want it untouched", r.Out, b)
			}
			if _, err := os.Lstat(r.Out + ".moved"); err != nil {
				t.Errorf("the moved kubeconfig: %v, want it untouched", err)
			}
		})
	}
}

func TestListShowsACertificateThatIsNotValidYet(t *testing.T) {
	f := newFixture(t)
	if _, err := Issue(t.Context(), f.d, f.req("alice")); err != nil {
		t.Fatal(err)
	}
	f.d.Now = func() time.Time { return now.Add(-10 * time.Minute) }
	rows, err := List(t.Context(), f.d)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].State != StateNotYetValid {
		t.Errorf("rows = %+v, want alice's certificate %s", rows, StateNotYetValid)
	}
}

func TestARecordNamedForAnotherCertificateIsUnreadable(t *testing.T) {
	f := newFixture(t)
	if _, err := Issue(t.Context(), f.d, f.req("bob", "devs")); err != nil {
		t.Fatal(err)
	}
	cms := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	orig := f.records(t)[0]
	forged := orig.DeepCopy()
	forged.Name, forged.ResourceVersion = RecordPrefix+"forged", ""
	if _, err := cms.Create(t.Context(), forged, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cms.Delete(t.Context(), orig.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Issue(t.Context(), f.d, f.req("alice", "devs")); err != nil {
		t.Fatalf("Issue with a group only a forged record carries = %v, want success", err)
	}
	rows, err := List(t.Context(), f.d)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range rows {
		if r.Record == forged.Name {
			found = true
			if r.State != StateUnreadable || r.Name != "" {
				t.Errorf("forged record row = %+v, want an unreadable row", r)
			}
		}
	}
	if !found {
		t.Errorf("rows = %+v, want the forged record listed", rows)
	}
}

func TestListShowsEachState(t *testing.T) {
	f := newFixture(t)
	for _, r := range []Request{f.req("alice"), f.req("bob")} {
		if _, err := Issue(t.Context(), f.d, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"carol", "dave"} {
		short := f.req(name)
		short.TTL = time.Hour
		if _, err := Issue(t.Context(), f.d, short); err != nil {
			t.Fatal(err)
		}
	}
	for _, cm := range f.records(t) {
		if cn := mustParse(t, []byte(cm.Data["certificate"])).Subject.CommonName; cn == "bob" || cn == "dave" {
			if err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(t.Context(), cm.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: RecordPrefix + "broken", Namespace: metav1.NamespaceSystem, Labels: map[string]string{RecordLabel: "true"}},
		Data:       map[string]string{"certificate": "junk"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.d.Now = func() time.Time { return now.Add(2 * time.Hour) }
	rows, err := List(t.Context(), f.d)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Name+"/"+r.Record] = r.State
	}
	want := map[string]string{"/" + RecordPrefix + "broken": StateUnreadable}
	for _, r := range rows {
		switch r.Name {
		case "alice":
			want["alice/"+r.Record] = StateValid
		case "bob":
			want["bob/"] = StateUnrecorded
		case "carol":
			want["carol/"+r.Record] = StateExpired
		case "dave":
			want["dave/"] = StateExpired
		}
	}
	if len(rows) != 5 || len(got) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (rows %+v)", k, got[k], v, rows)
		}
	}

	other, _ := pki.GenerateCA("new-root", nil)
	f.d.Trust = func() ([]byte, error) {
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Cert.Raw}), nil
	}
	rows, err = List(t.Context(), f.d)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == "alice" && r.State != StateUntrusted {
			t.Errorf("alice after a CA rotation = %q, want %q", r.State, StateUntrusted)
		}
	}
}

func TestListReadsEveryPageAndRefusesTooMany(t *testing.T) {
	f := newFixture(t)
	page := func(n int, cont string) *corev1.ConfigMapList {
		l := &corev1.ConfigMapList{ListMeta: metav1.ListMeta{Continue: cont}}
		for i := range n {
			l.Items = append(l.Items, corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: RecordPrefix + cont + strconv.Itoa(i), Labels: map[string]string{RecordLabel: "true"}}})
		}
		return l
	}
	var calls int
	f.cs.PrependReactor("list", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if a.(k8stesting.ListActionImpl).ListOptions.Continue == "" {
			return true, page(500, "p2"), nil
		}
		return true, page(3, ""), nil
	})
	rows, err := List(t.Context(), f.d)
	if err != nil || len(rows) != 503 || calls != 2 {
		t.Fatalf("List over two pages = %d rows, %d calls, %v; want 503 rows in 2 calls", len(rows), calls, err)
	}
	f.cs.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, page(MaxRecords+1, ""), nil
	})
	if _, err := List(t.Context(), f.d); err == nil || !strings.Contains(err.Error(), "more than 10000 user certificate records") {
		t.Errorf("List over the cap = %v, want a refusal", err)
	}
}
