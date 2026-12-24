// Package usercert issues client certificates to named people through the CSR API and lists them.
package usercert

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/certificate/csr"
	"k8s.io/client-go/util/keyutil"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/pki"
)

const (
	// RecordLabel marks the kube-system ConfigMaps that record an issued user certificate.
	RecordLabel = "stratum.ciq.com/user-cert"
	// RecordPrefix starts each record's name; the rest is the certificate's SHA-256, cut to 16 hex.
	RecordPrefix = "stratum-user-cert-"
	// MinTTL is the shortest lifetime the CSR API accepts.
	MinTTL = k8sutil.UserCertMinSeconds * time.Second
	// ApproveReason marks the approvals issue-user makes.
	ApproveReason = "StratumIssueUser"
	// MaxRecords bounds how many records List reads before it refuses.
	MaxRecords = 10000
	// PruneAfter is how long a record stays once its certificate has expired.
	PruneAfter = 30 * 24 * time.Hour

	migrateEtcd = "sudo /usr/local/bin/stratum certs migrate-etcd-ca --cluster --yes"
	reservedFor = "reserved for Stratum or Kubernetes"
	// requestPrefix starts the name issue-user gives each certificate request.
	requestPrefix = "stratum-issue-user-"
	clusterName   = "stratum"
	// signSlack covers the controller-manager backdating NotBefore.
	signSlack = 5 * time.Minute
)

// Deps are the cluster and node reads Issue and List need.
type Deps struct {
	Client kubernetes.Interface
	// EtcdAcceptsRoot lists control planes whose etcd may accept a root-signed client certificate.
	EtcdAcceptsRoot func(context.Context) ([]string, error)
	// RotationInProgress describes an unfinished CA rotation, or is "".
	RotationInProgress func(context.Context) (string, error)
	// Fence takes the cluster maintenance lease, which rotate-ca --cluster also takes.
	Fence func() (*k8sutil.MaintenanceLease, error)
	// Trust is the cluster's CA bundle in PEM.
	Trust func() ([]byte, error)
	// ServingCert is this node's apiserver serving certificate.
	ServingCert func() (*x509.Certificate, error)
	Now         func() time.Time
	// Wait bounds approval and signing.
	Wait time.Duration
}

// Request is one certificate to issue.
type Request struct {
	Name             string
	Groups           []string
	TTL              time.Duration
	Server           string
	Out              string
	AllowSharedGroup bool
	IssuedBy         string
}

// Issued describes a certificate Issue wrote.
type Issued struct {
	Name     string
	Groups   []string
	NotAfter time.Time
	Serial   string
	Record   string
	Warnings []string
}

// Validate refuses a name or group Stratum reserves, or one the certificate cannot carry.
func Validate(name string, groups []string) error {
	if name == "" {
		return errors.New("a user certificate needs a name (--name)")
	}
	reserved := map[string]bool{}
	for _, s := range pki.LeafSpecs("", "", nil) {
		reserved[s.CN] = true
	}
	if reserved[name] || isSystem(name) {
		return fmt.Errorf("the name %q is %s; choose a person's name", name, reservedFor)
	}
	if strings.Contains(name, ",") {
		return fmt.Errorf("the name %q contains a comma", name)
	}
	seen := map[string]bool{}
	for _, g := range groups {
		switch {
		case g == "":
			return errors.New("a group name is empty")
		case isSystem(g):
			return fmt.Errorf("the group %q is %s", g, reservedFor)
		case strings.Contains(g, ","):
			return fmt.Errorf("the group %q contains a comma", g)
		case seen[g]:
			return fmt.Errorf("the group %q is named twice", g)
		}
		seen[g] = true
	}
	return nil
}

func isSystem(s string) bool {
	return strings.HasPrefix(s, "system:") || strings.HasPrefix(s, "stratum:")
}

// MaxTTL reads the cluster's longest user-certificate lifetime; an absent ConfigMap is the default.
func MaxTTL(ctx context.Context, cs kubernetes.Interface) (time.Duration, error) {
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return k8sutil.DefaultUserCertMaxSeconds * time.Second, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s/%s: %w", metav1.NamespaceSystem, k8sutil.UserCertConfigMap, err)
	}
	n, err := k8sutil.ParseUserCertMax(cm.Data[k8sutil.UserCertMaxKey])
	if err != nil {
		return 0, fmt.Errorf("%s/%s %w", metav1.NamespaceSystem, k8sutil.UserCertConfigMap, err)
	}
	return time.Duration(n) * time.Second, nil
}

// Issue creates, approves and checks a user certificate, records it and writes its kubeconfig to r.Out.
func Issue(ctx context.Context, d Deps, r Request) (*Issued, error) {
	if err := Validate(r.Name, r.Groups); err != nil {
		return nil, err
	}
	if err := checkOut(r.Out); err != nil {
		return nil, err
	}
	if err := checkServer(d, r.Server); err != nil {
		return nil, err
	}
	// Held until return, so no CA rotation starts between the check below and the kubeconfig write.
	fence, err := d.Fence()
	if err != nil {
		return nil, fmt.Errorf("take the cluster maintenance lease: %w", err)
	}
	defer fence.Release()
	if busy, err := d.RotationInProgress(ctx); err != nil {
		return nil, err
	} else if busy != "" {
		return nil, fmt.Errorf("a CA rotation is in progress (%s); a certificate issued now stops working when it finishes. Finish it first", busy)
	}
	open, err := d.EtcdAcceptsRoot(ctx)
	if err != nil {
		return nil, fmt.Errorf("check that etcd refuses root-signed client certificates: %w", err)
	}
	if len(open) > 0 {
		return nil, fmt.Errorf("etcd on %s may accept any certificate the cluster root signs, so a user certificate "+
			"could read and write etcd directly. Migrate etcd to its own CA first: `%s`", strings.Join(open, ", "), migrateEtcd)
	}
	maxTTL, err := MaxTTL(ctx, d.Client)
	if err != nil {
		return nil, err
	}
	if r.TTL < MinTTL || r.TTL > maxTTL {
		return nil, fmt.Errorf("--ttl %s is outside %s to %s, the cluster maximum (%s/%s %s)",
			r.TTL, MinTTL, maxTTL, metav1.NamespaceSystem, k8sutil.UserCertConfigMap, k8sutil.UserCertMaxKey)
	}
	// The controller-manager would shorten it without saying so.
	if r.TTL > pki.LeafValidity {
		return nil, fmt.Errorf("--ttl %s is longer than %s, the longest the controller-manager signs a certificate for", r.TTL, pki.LeafValidity)
	}
	warnings, err := checkGroups(ctx, d, r)
	if err != nil {
		return nil, err
	}
	trust, err := d.Trust()
	if err != nil {
		return nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: r.Name, Organization: r.Groups},
	}, key)
	if err != nil {
		return nil, err
	}
	// A name chosen here lets a create whose answer was lost be found and deleted.
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}
	want := requestPrefix + hex.EncodeToString(suffix)
	reqPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	ttl := r.TTL
	usages := []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth}
	// Not cancelled by an interrupt: a create cut short can still land.
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	name, uid, err := csr.RequestCertificateWithContext(createCtx, d.Client, reqPEM, want,
		certificatesv1.KubeAPIServerClientSignerName, &ttl, usages, key)
	cancelCreate()
	if err != nil {
		return nil, fmt.Errorf("create the certificate request: %w%s", err, abandonUnconfirmed(d.Client, want, reqPEM))
	}
	certPEM, err := approveAndWait(ctx, d, name, uid)
	if err == nil {
		err = checkCert(certPEM, r, trust, &key.PublicKey, d.Now())
	}
	if err != nil {
		return nil, fmt.Errorf("certificate request %s: %w%s", name, err, abandon(d.Client, name, uid))
	}
	cert, _ := parseCert(certPEM)
	record := RecordName(cert)
	// Not cancelled by an interrupt, and deleted on any error: a create cut short can still land.
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	err = writeRecord(recordCtx, d, record, certPEM, r.IssuedBy)
	cancelRecord()
	if err == nil {
		// An interrupt during the create stops here, before any key reaches disk.
		err = ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("record certificate %s: %w; no kubeconfig was written%s%s",
			serial(cert), err, dropRecord(d.Client, record), abandon(d.Client, name, uid))
	}
	if err := fence.Confirm(ctx); err != nil {
		return nil, fmt.Errorf("lost the cluster maintenance lease, so a CA rotation may have started: %w; no kubeconfig was written%s%s",
			err, dropRecord(d.Client, record), abandon(d.Client, name, uid))
	}
	var created os.FileInfo
	keyPEM, err := keyutil.MarshalPrivateKeyToPEM(key)
	if err == nil {
		created, err = writeKubeconfig(r, trust, certPEM, keyPEM)
	}
	if err != nil {
		gone, note := takeBack(r.Out, created, err)
		if !gone {
			return nil, fmt.Errorf("write %s: %w%s; the record kube-system/%s was kept so list-users still shows the certificate: "+
				"once no copy of the key is left, run %s%s", r.Out, err, note, record, deleteRecordCmd(record), abandon(d.Client, name, uid))
		}
		return nil, fmt.Errorf("write %s: %w%s%s%s", r.Out, err, note, dropRecord(d.Client, record), abandon(d.Client, name, uid))
	}
	return &Issued{Name: r.Name, Groups: r.Groups, NotAfter: cert.NotAfter, Serial: serial(cert), Record: record, Warnings: warnings}, nil
}

func checkOut(out string) error {
	if !filepath.IsAbs(out) {
		return fmt.Errorf("--out %q is not an absolute path", out)
	}
	if _, err := os.Lstat(out); err == nil {
		return fmt.Errorf("--out %s already exists", out)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if fi, err := os.Stat(filepath.Dir(out)); err != nil || !fi.IsDir() {
		return fmt.Errorf("--out %s: the directory %s does not exist", out, filepath.Dir(out))
	}
	return nil
}

func checkServer(d Deps, server string) error {
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("--server %q is not an https URL", server)
	}
	cert, err := d.ServingCert()
	if err != nil {
		return err
	}
	if err := cert.VerifyHostname(u.Hostname()); err != nil {
		names := append([]string{}, cert.DNSNames...)
		for _, ip := range cert.IPAddresses {
			names = append(names, ip.String())
		}
		return fmt.Errorf("--server %s: the apiserver's certificate does not name %s, so the kubeconfig would fail TLS. It names %s",
			server, u.Hostname(), strings.Join(names, ", "))
	}
	return nil
}

// checkGroups prunes long-expired records and refuses, or with AllowSharedGroup warns of, a shared group.
func checkGroups(ctx context.Context, d Deps, r Request) ([]string, error) {
	recs, err := listRecords(ctx, d.Client)
	if err != nil {
		return nil, err
	}
	now := d.Now()
	var warnings []string
	for _, rec := range recs {
		if rec.cert == nil {
			continue
		}
		if now.Sub(rec.cert.NotAfter) > PruneAfter {
			if err := d.Client.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(ctx, rec.name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("prune the expired record %s: %w", rec.name, err)
			}
			continue
		}
		if rec.cert.Subject.CommonName == r.Name || now.After(rec.cert.NotAfter) {
			continue
		}
		for _, g := range rec.cert.Subject.Organization {
			if !slices.Contains(r.Groups, g) {
				continue
			}
			shared := fmt.Sprintf("the group %q is also on %s's certificate, so removing one person's access by group "+
				"would remove both", g, rec.cert.Subject.CommonName)
			if !r.AllowSharedGroup {
				return nil, errors.New(shared + ". Bind rights to the user name instead, or pass --allow-shared-group")
			}
			if !slices.Contains(warnings, shared) {
				warnings = append(warnings, shared)
			}
		}
	}
	return warnings, nil
}

func approveAndWait(ctx context.Context, d Deps, name string, uid types.UID) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, d.Wait)
	defer cancel()
	csrs := d.Client.CertificatesV1().CertificateSigningRequests()
	req, err := csrs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if req.UID != uid {
		return nil, fmt.Errorf("the request was replaced by another of the same name (UID %s, not %s); refusing to approve it", req.UID, uid)
	}
	req.Status.Conditions = append(req.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type: certificatesv1.CertificateApproved, Status: corev1.ConditionTrue,
		Reason: ApproveReason, Message: "approved by stratum certs issue-user",
	})
	if _, err := csrs.UpdateApproval(ctx, name, req, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("approve: %w", err)
	}
	return csr.WaitForCertificate(ctx, d.Client, name, uid)
}

func checkCert(certPEM []byte, r Request, trust []byte, pub *ecdsa.PublicKey, now time.Time) error {
	cert, err := parseCert(certPEM)
	if err != nil {
		return err
	}
	if !pub.Equal(cert.PublicKey) {
		return errors.New("the signed certificate is not for the key this command generated")
	}
	// DER sorts a SET OF, so the signed O order need not match the request's.
	if cert.Subject.CommonName != r.Name || !slices.Equal(slices.Sorted(slices.Values(cert.Subject.Organization)), slices.Sorted(slices.Values(r.Groups))) {
		return fmt.Errorf("the signed certificate names %q in %v, not %q in %v",
			cert.Subject.CommonName, cert.Subject.Organization, r.Name, r.Groups)
	}
	if life := cert.NotAfter.Sub(cert.NotBefore); life > r.TTL+signSlack {
		return fmt.Errorf("the signed certificate lives %s, longer than the requested %s", life, r.TTL)
	}
	if now.Before(cert.NotBefore) {
		return fmt.Errorf("the signed certificate is not valid until %s and this node's clock reads %s; check the clocks on the control planes",
			cert.NotBefore.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if err := verify(cert, trust, now); err != nil {
		return fmt.Errorf("the signed certificate does not chain to the cluster CA: %w", err)
	}
	return nil
}

func verify(cert *x509.Certificate, trust []byte, now time.Time) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(trust) {
		return errors.New("the cluster CA bundle holds no certificate")
	}
	_, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, CurrentTime: now})
	return err
}

// abandonUnconfirmed deletes the request a failed create may still have stored under name.
func abandonUnconfirmed(cs kubernetes.Interface, name string, reqPEM []byte) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := cs.CertificatesV1().CertificateSigningRequests().Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return " (no request was stored)"
	case err != nil:
		return fmt.Sprintf(" (the request %s may have been stored, and a pending request blocks CA rotation finalize; "+
			"check for it and delete it: `sudo /usr/local/bin/stratum kubectl delete csr %s`)", name, name)
	case !bytes.Equal(got.Spec.Request, reqPEM):
		return " (the request now under that name is another's; it was left alone)"
	}
	return abandon(cs, name, got.UID)
}

// abandon deletes a request Issue gave up on; a fresh context lets it run after an interrupt.
func abandon(cs kubernetes.Interface, name string, uid types.UID) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	err := cs.CertificatesV1().CertificateSigningRequests().Delete(ctx, name, opts)
	if apierrors.IsConflict(err) {
		return " (the request now under that name is another's; it was left alone)"
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Sprintf(" (a pending request blocks CA rotation finalize; delete it: `sudo /usr/local/bin/stratum kubectl delete csr %s`)", name)
	}
	return " (the request was deleted)"
}

func dropRecord(cs kubernetes.Interface, name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return " (delete its record: " + deleteRecordCmd(name) + ")"
	}
	return " (its record was deleted)"
}

func deleteRecordCmd(name string) string {
	return fmt.Sprintf("`sudo /usr/local/bin/stratum kubectl -n %s delete configmap %s`", metav1.NamespaceSystem, name)
}

// RecordName is the kube-system ConfigMap that records cert.
func RecordName(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return RecordPrefix + hex.EncodeToString(sum[:8])
}

func serial(cert *x509.Certificate) string { return cert.SerialNumber.Text(16) }

func writeRecord(ctx context.Context, d Deps, name string, certPEM []byte, issuedBy string) error {
	_, err := d.Client.CoreV1().ConfigMaps(metav1.NamespaceSystem).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceSystem, Labels: map[string]string{RecordLabel: "true"}},
		Data:       map[string]string{"certificate": string(certPEM), "issuedBy": issuedBy},
	}, metav1.CreateOptions{})
	return err
}

// Seams for the kubeconfig write and its cleanup.
var (
	createKubeconfig = atomicfile.CreateExclusive
	removeKubeconfig = os.Remove
	syncOutDir       = atomicfile.SyncDir
)

// writeKubeconfig returns the created file's FileInfo whenever the file reached r.Out, even with an error.
func writeKubeconfig(r Request, ca, certPEM, keyPEM []byte) (os.FileInfo, error) {
	cfg := clientcmdapi.NewConfig()
	ctxName := r.Name + "@" + clusterName
	cfg.Clusters[clusterName] = &clientcmdapi.Cluster{Server: r.Server, CertificateAuthorityData: ca}
	cfg.AuthInfos[r.Name] = &clientcmdapi.AuthInfo{ClientCertificateData: certPEM, ClientKeyData: keyPEM}
	cfg.Contexts[ctxName] = &clientcmdapi.Context{Cluster: clusterName, AuthInfo: r.Name}
	cfg.CurrentContext = ctxName
	b, err := clientcmd.Write(*cfg)
	if err != nil {
		return nil, err
	}
	return createKubeconfig(r.Out, b, 0o600)
}

// takeBack removes the kubeconfig a failed write created at path, leaving any other file there alone.
// gone is true only when no copy of the new key can be left on disk.
func takeBack(path string, created os.FileInfo, cause error) (gone bool, note string) {
	if created != nil {
		cur, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, fmt.Sprintf(" (the kubeconfig is no longer at %s; if it was moved, a copy of the key remains)", path)
		case err != nil:
			return false, fmt.Sprintf(" (could not inspect %s to remove the kubeconfig (%v): delete it)", path, err)
		case !os.SameFile(cur, created):
			return false, fmt.Sprintf(" (the file now at %s is not the one this command wrote, so it was left in place; "+
				"if the kubeconfig was moved, a copy of the key remains)", path)
		default:
			if err := removeKubeconfig(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, fmt.Sprintf(" (the kubeconfig could NOT be removed (%v): delete %s)", err, path)
			}
			if err := syncOutDir(filepath.Dir(path)); err != nil {
				return false, fmt.Sprintf(" (the kubeconfig was removed, but the removal could not be made durable (%v): check that %s is gone)", err, path)
			}
			note = " (the kubeconfig was removed)"
		}
	}
	if errors.Is(cause, atomicfile.ErrStrayCopy) {
		return false, note + " (the temporary file named above holds the key: delete it)"
	}
	return true, note
}

func parseCert(certPEM []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(certPEM)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("the signed certificate is not PEM")
	}
	return x509.ParseCertificate(b.Bytes)
}

type record struct {
	name     string
	cert     *x509.Certificate
	issuedBy string
}

func listRecords(ctx context.Context, cs kubernetes.Interface) ([]record, error) {
	var out []record
	opts := metav1.ListOptions{LabelSelector: RecordLabel + "=true", Limit: 500}
	for {
		l, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("list user certificate records: %w", err)
		}
		for _, cm := range l.Items {
			cert, _ := parseCert([]byte(cm.Data["certificate"]))
			// The MCP server guards records by name, so only a name that matches its certificate counts.
			if cert != nil && RecordName(cert) != cm.Name {
				cert = nil
			}
			out = append(out, record{name: cm.Name, cert: cert, issuedBy: cm.Data["issuedBy"]})
		}
		if len(out) > MaxRecords {
			return nil, fmt.Errorf("more than %d user certificate records in %s; delete old %s* ConfigMaps", MaxRecords, metav1.NamespaceSystem, RecordPrefix)
		}
		if l.Continue == "" {
			return out, nil
		}
		opts.Continue = l.Continue
	}
}

// Row is one certificate List shows.
type Row struct {
	Name     string
	Groups   []string
	NotAfter time.Time
	State    string
	Record   string
	IssuedBy string
}

// States a Row can have.
const (
	StateValid       = "valid"
	StateExpired     = "expired"
	StateNotYetValid = "not-yet-valid"
	StateUntrusted   = "untrusted"
	StateUnrecorded  = "unrecorded"
	StateUnreadable  = "unreadable"
)

// List returns every recorded user certificate, plus signed ones still in the CSR API with no record.
func List(ctx context.Context, d Deps) ([]Row, error) {
	recs, err := listRecords(ctx, d.Client)
	if err != nil {
		return nil, err
	}
	trust, err := d.Trust()
	if err != nil {
		return nil, err
	}
	now := d.Now()
	rows := make([]Row, 0, len(recs))
	recorded := map[string]bool{}
	for _, rec := range recs {
		recorded[rec.name] = true
		if rec.cert == nil {
			rows = append(rows, Row{Record: rec.name, State: StateUnreadable, IssuedBy: rec.issuedBy})
			continue
		}
		rows = append(rows, row(rec.cert, rec.name, rec.issuedBy, trust, now))
	}
	csrs, err := d.Client.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{
		FieldSelector: "spec.signerName=" + certificatesv1.KubeAPIServerClientSignerName,
	})
	if err != nil {
		return nil, fmt.Errorf("list certificate requests: %w", err)
	}
	for _, c := range csrs.Items {
		cert, err := parseCert(c.Status.Certificate)
		if err != nil || recorded[RecordName(cert)] {
			continue
		}
		r := row(cert, "", "", trust, now)
		if r.State == StateValid {
			r.State = StateUnrecorded
		}
		rows = append(rows, r)
	}
	slices.SortStableFunc(rows, func(a, b Row) int { return strings.Compare(a.Name, b.Name) })
	return rows, nil
}

func row(cert *x509.Certificate, rec, issuedBy string, trust []byte, now time.Time) Row {
	r := Row{Name: cert.Subject.CommonName, Groups: cert.Subject.Organization, NotAfter: cert.NotAfter, Record: rec, IssuedBy: issuedBy, State: StateValid}
	switch {
	case now.After(cert.NotAfter):
		r.State = StateExpired
	case now.Before(cert.NotBefore):
		r.State = StateNotYetValid
	case verify(cert, trust, now) != nil:
		r.State = StateUntrusted
	}
	return r
}
