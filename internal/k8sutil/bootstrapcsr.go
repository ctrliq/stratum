package k8sutil

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ctrliq/stratum/internal/version"
)

// Written by the operator on a pending bootstrap CSR, for kubectl users and the waiting worker.
const (
	NodeClientPendingAnnotation     = "stratum.ciq.com/node-client-pending"
	NodeClientPendingCodeAnnotation = "stratum.ciq.com/node-client-pending-code"
	NodeClientRequestedAnnotation   = "stratum.ciq.com/requested-node"
)

// Reason codes, so the worker picks its advice without parsing the operator's free text.
const (
	NodeClientPendingRegistered       = "registered"
	NodeClientPendingClaimedByRequest = "claimed-by-request"
	NodeClientPendingHeldByClaim      = "held-by-claim"
	NodeClientPendingTokenLookup      = "token-lookup"
)

// ErrNoKubeletClientCert is returned until TLS bootstrap issues the kubelet its certificate.
var ErrNoKubeletClientCert = errors.New("the kubelet has no client certificate yet: TLS bootstrap has not finished")

// KubeletClientCertMissing takes the cert path from kubelet.kubeconfig, which may move it.
func KubeletClientCertMissing() bool {
	path := filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig")
	cfg, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	if err := clientcmd.ResolveLocalPaths(cfg); err != nil {
		return false
	}
	current := cfg.Contexts[cfg.CurrentContext]
	if current == nil {
		return false
	}
	user := cfg.AuthInfos[current.AuthInfo]
	if user == nil || user.ClientCertificate == "" || len(user.ClientCertificateData) != 0 {
		return false
	}
	_, err = os.Stat(user.ClientCertificate)
	return errors.Is(err, fs.ErrNotExist)
}

const (
	BootstrapCSRPending  = "pending"
	BootstrapCSRApproved = "approved"
	BootstrapCSRDenied   = "denied"
	BootstrapCSRFailed   = "failed"
)

// Reason is the operator's pending reason, or the message of a denial or failure.
type BootstrapCSR struct {
	Name     string
	Created  time.Time
	Decision string
	Reason   string
	Code     string
}

// Bounds one poll's list on a cluster with many CSRs.
const (
	bootstrapCSRPageSize = 500
	bootstrapCSRMaxPages = 10
)

// BootstrapClient returns a client on the join token and the token's id.
func BootstrapClient() (kubernetes.Interface, string, error) {
	raw, err := clientcmd.LoadFromFile(version.BootstrapKubeconfig)
	if err != nil {
		return nil, "", err
	}
	current := raw.Contexts[raw.CurrentContext]
	if current == nil || raw.AuthInfos[current.AuthInfo] == nil {
		return nil, "", fmt.Errorf("%s names no join token", version.BootstrapKubeconfig)
	}
	id, _, ok := strings.Cut(raw.AuthInfos[current.AuthInfo].Token, ".")
	if !ok || id == "" {
		return nil, "", fmt.Errorf("the join token in %s is not of the form <id>.<secret>", version.BootstrapKubeconfig)
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, "", err
	}
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	return cs, id, err
}

// OwnBootstrapCSRs lists tokenID's node-client CSRs for node; cutOff means the page cap was hit.
func OwnBootstrapCSRs(ctx context.Context, cs kubernetes.Interface, tokenID, node string) (csrs []BootstrapCSR, cutOff bool, err error) {
	opts := metav1.ListOptions{
		FieldSelector: "spec.signerName=" + certv1.KubeAPIServerClientKubeletSignerName,
		Limit:         bootstrapCSRPageSize,
	}
	for page := 0; ; page++ {
		if page == bootstrapCSRMaxPages {
			cutOff = true
			break
		}
		list, err := cs.CertificatesV1().CertificateSigningRequests().List(ctx, opts)
		if err != nil {
			return nil, false, err
		}
		for i := range list.Items {
			if c, ok := ownBootstrapCSR(&list.Items[i], tokenID, node); ok {
				csrs = append(csrs, c)
			}
		}
		if opts.Continue = list.Continue; opts.Continue == "" {
			break
		}
	}
	sort.SliceStable(csrs, func(i, j int) bool { return csrs[i].Created.Before(csrs[j].Created) })
	return csrs, cutOff, nil
}

// Anyone holding the token picks the CSR name, and the worker prints it into a root command.
// kubelet names a request csr-<random> or node-csr-<base64url digest>, so both cases and _ are allowed;
// the first character is never - so the name cannot read as a kubectl flag.
var safeCSRName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)

// SafeCSRName reports whether a CSR's name can be printed into a command.
func SafeCSRName(name string) bool { return safeCSRName.MatchString(name) }

func ownBootstrapCSR(csr *certv1.CertificateSigningRequest, tokenID, node string) (BootstrapCSR, bool) {
	if csr.Spec.Username != "system:bootstrap:"+tokenID || !SafeCSRName(csr.Name) {
		return BootstrapCSR{}, false
	}
	block, _ := pem.Decode(csr.Spec.Request)
	if block == nil {
		return BootstrapCSR{}, false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || req.Subject.CommonName != "system:node:"+node {
		return BootstrapCSR{}, false
	}
	c := BootstrapCSR{Name: csr.Name, Created: csr.CreationTimestamp.Time, Decision: BootstrapCSRPending,
		Reason: csr.Annotations[NodeClientPendingAnnotation], Code: csr.Annotations[NodeClientPendingCodeAnnotation]}
	for _, cond := range csr.Status.Conditions {
		switch cond.Type {
		case certv1.CertificateDenied:
			return BootstrapCSR{Name: c.Name, Created: c.Created, Decision: BootstrapCSRDenied, Reason: cond.Message}, true
		case certv1.CertificateFailed:
			return BootstrapCSR{Name: c.Name, Created: c.Created, Decision: BootstrapCSRFailed, Reason: cond.Message}, true
		case certv1.CertificateApproved:
			c.Decision, c.Reason, c.Code = BootstrapCSRApproved, "", ""
		}
	}
	return c, true
}

// IsBootstrapNodeClientCSR reports a join token's request for a kubelet client
// certificate. It excludes renewals by an existing node, which
// stratum-csr-renewal leaves to the upstream approver.
func IsBootstrapNodeClientCSR(csr *certv1.CertificateSigningRequest) bool {
	return csr.Spec.SignerName == certv1.KubeAPIServerClientKubeletSignerName &&
		strings.HasPrefix(csr.Spec.Username, "system:bootstrap:") &&
		slices.Contains(csr.Spec.Groups, "system:bootstrappers")
}

// CSRNodeName is the node name a client CSR asks for.
func CSRNodeName(csr *certv1.CertificateSigningRequest) (string, bool) {
	block, _ := pem.Decode(csr.Spec.Request)
	if block == nil {
		return "", false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return "", false
	}
	return strings.CutPrefix(req.Subject.CommonName, "system:node:")
}

// CSRApproved reports an approval that no denial or failure sits beside.
func CSRApproved(csr *certv1.CertificateSigningRequest) bool {
	approved := false
	for _, c := range csr.Status.Conditions {
		switch c.Type {
		case certv1.CertificateDenied, certv1.CertificateFailed:
			return false
		case certv1.CertificateApproved:
			approved = true
		}
	}
	return approved
}

// ApprovedBootstrapCSR returns an approved bootstrap CSR for node, or nil.
func ApprovedBootstrapCSR(ctx context.Context, cs kubernetes.Interface, node string) (*certv1.CertificateSigningRequest, error) {
	list, err := cs.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{
		FieldSelector: "spec.signerName=" + certv1.KubeAPIServerClientKubeletSignerName,
	})
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		csr := &list.Items[i]
		if !IsBootstrapNodeClientCSR(csr) || !CSRApproved(csr) {
			continue
		}
		if name, ok := CSRNodeName(csr); ok && name == node {
			return csr, nil
		}
	}
	return nil, nil
}
