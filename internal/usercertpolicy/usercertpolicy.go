// Package usercertpolicy caps the lifetime of the client certificates the apiserver signs for people.
package usercertpolicy

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"reflect"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/k8sutil"
)

const (
	maxVariable = "max"
	// minSeconds is the shortest lifetime the CSR API accepts.
	minSeconds = 600
)

func policy() (*admissionregistrationv1.MutatingAdmissionPolicy, *admissionregistrationv1.MutatingAdmissionPolicyBinding, error) {
	docs := bytes.Split(addons.RenderUserCertPolicy(), []byte("\n---\n"))
	if len(docs) != 2 {
		return nil, nil, fmt.Errorf("the %s stack has %d documents, want the policy and its binding", k8sutil.UserCertPolicy, len(docs))
	}
	var p admissionregistrationv1.MutatingAdmissionPolicy
	var b admissionregistrationv1.MutatingAdmissionPolicyBinding
	if err := yaml.UnmarshalStrict(docs[0], &p); err != nil {
		return nil, nil, fmt.Errorf("decode the %s policy: %w", k8sutil.UserCertPolicy, err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &b); err != nil {
		return nil, nil, fmt.Errorf("decode the %s binding: %w", k8sutil.UserCertPolicy, err)
	}
	if maxIndex(&p) < 0 {
		return nil, nil, fmt.Errorf("the %s policy has no %q variable", k8sutil.UserCertPolicy, maxVariable)
	}
	return &p, &b, nil
}

func maxIndex(p *admissionregistrationv1.MutatingAdmissionPolicy) int {
	for i, v := range p.Spec.Variables {
		if v.Name == maxVariable {
			return i
		}
	}
	return -1
}

func parseSeconds(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= minSeconds && n <= math.MaxInt32
}

// maximum reads the admin's maximum, creating the ConfigMap with the default if it is absent.
// A value it cannot use comes back as a warning instead.
func maximum(ctx context.Context, cs kubernetes.Interface) (int, string, error) {
	cms := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	cm, err := cms.Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		cm, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: k8sutil.UserCertConfigMap, Namespace: metav1.NamespaceSystem},
			Data:       map[string]string{k8sutil.UserCertMaxKey: strconv.Itoa(k8sutil.DefaultUserCertMaxSeconds)},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			cm, err = cms.Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
		}
	}
	if err != nil {
		return 0, "", fmt.Errorf("read %s/%s: %w", metav1.NamespaceSystem, k8sutil.UserCertConfigMap, err)
	}
	v, ok := cm.Data[k8sutil.UserCertMaxKey]
	if !ok {
		return 0, fmt.Sprintf("%s/%s has no %s", metav1.NamespaceSystem, k8sutil.UserCertConfigMap, k8sutil.UserCertMaxKey), nil
	}
	n, ok := parseSeconds(v)
	if !ok {
		return 0, fmt.Sprintf("%s/%s %s is %q, want whole seconds from %d to %d",
			metav1.NamespaceSystem, k8sutil.UserCertConfigMap, k8sutil.UserCertMaxKey, v, minSeconds, math.MaxInt32), nil
	}
	return n, "", nil
}

// Ensure writes the admin's maximum into the shipped policy and restores the policy and binding.
// For a maximum it cannot use, it keeps the policy's current one and returns a warning.
func Ensure(ctx context.Context, cs kubernetes.Interface) (string, error) {
	want, wantBinding, err := policy()
	if err != nil {
		return "", err
	}
	policies := cs.AdmissionregistrationV1().MutatingAdmissionPolicies()
	maxSecs, warning, err := maximum(ctx, cs)
	if err != nil {
		return "", err
	}
	keep := warning != ""
	if keep {
		maxSecs = k8sutil.DefaultUserCertMaxSeconds
	}
	wantMax := &want.Spec.Variables[maxIndex(want)].Expression
	*wantMax = strconv.Itoa(maxSecs)

	if _, err := policies.Create(ctx, want, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create the %s policy: %w", want.Name, err)
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur, err := policies.Get(ctx, want.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if keep {
				// Read on every attempt: a maximum another control plane wrote meanwhile is the one to keep.
				maxSecs = k8sutil.DefaultUserCertMaxSeconds
				if i := maxIndex(cur); i >= 0 {
					if n, ok := parseSeconds(cur.Spec.Variables[i].Expression); ok {
						maxSecs = n
					}
				}
				*wantMax = strconv.Itoa(maxSecs)
			}
			if reflect.DeepEqual(cur.Spec, want.Spec) {
				return nil
			}
			cur.Spec = want.Spec
			_, err = policies.Update(ctx, cur, metav1.UpdateOptions{})
			return err
		}); err != nil {
			return "", fmt.Errorf("restore the %s policy: %w", want.Name, err)
		}
	}
	if keep {
		warning = fmt.Sprintf("%s; user certificates stay capped at %d seconds", warning, maxSecs)
	}
	bindings := cs.AdmissionregistrationV1().MutatingAdmissionPolicyBindings()
	if _, err := bindings.Create(ctx, wantBinding, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create the %s binding: %w", wantBinding.Name, err)
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur, err := bindings.Get(ctx, wantBinding.Name, metav1.GetOptions{})
			if err != nil || reflect.DeepEqual(cur.Spec, wantBinding.Spec) {
				return err
			}
			cur.Spec = wantBinding.Spec
			_, err = bindings.Update(ctx, cur, metav1.UpdateOptions{})
			return err
		}); err != nil {
			return "", fmt.Errorf("restore the %s binding: %w", wantBinding.Name, err)
		}
	}
	return warning, nil
}
