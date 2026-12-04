package k8sutil

import (
	"bytes"
	"context"
	"fmt"
	"reflect"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"
)

// DecodeValidatingAdmissionPolicy reads a manifest of one
// ValidatingAdmissionPolicy and then its binding, named name.
func DecodeValidatingAdmissionPolicy(name string, manifest []byte) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	docs := bytes.Split(manifest, []byte("\n---\n"))
	if len(docs) != 2 {
		return nil, nil, fmt.Errorf("the %s stack has %d documents, want the policy and its binding", name, len(docs))
	}
	var p admissionregistrationv1.ValidatingAdmissionPolicy
	var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := yaml.UnmarshalStrict(docs[0], &p); err != nil {
		return nil, nil, fmt.Errorf("decode the %s policy: %w", name, err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &b); err != nil {
		return nil, nil, fmt.Errorf("decode the %s binding: %w", name, err)
	}
	return &p, &b, nil
}

// EnsureValidatingAdmissionPolicy creates the policy want and its binding
// wantBinding, or rewrites existing ones whose spec is not exactly theirs.
// Create-if-absent is not enough: an edited policy, or a binding that only
// warns or audits, enforces nothing. The comparison is the whole spec, so a
// shipped manifest spells out every field the apiserver defaults; a re-run
// against a policy already in place writes nothing.
func EnsureValidatingAdmissionPolicy(ctx context.Context, cs kubernetes.Interface, want *admissionregistrationv1.ValidatingAdmissionPolicy, wantBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
	policies := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	if _, err := policies.Create(ctx, want, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur, err := policies.Get(ctx, want.Name, metav1.GetOptions{})
			if err != nil || reflect.DeepEqual(cur.Spec, want.Spec) {
				return err
			}
			cur.Spec = want.Spec
			_, err = policies.Update(ctx, cur, metav1.UpdateOptions{})
			return err
		}); err != nil {
			return err
		}
	}
	bindings := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	if _, err := bindings.Create(ctx, wantBinding, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur, err := bindings.Get(ctx, wantBinding.Name, metav1.GetOptions{})
			if err != nil || reflect.DeepEqual(cur.Spec, wantBinding.Spec) {
				return err
			}
			cur.Spec = wantBinding.Spec
			_, err = bindings.Update(ctx, cur, metav1.UpdateOptions{})
			return err
		})
	}
	return nil
}
