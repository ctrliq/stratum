package usercertpolicy

import (
	"context"
	"errors"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

func ensure(t *testing.T, cs kubernetes.Interface) string {
	t.Helper()
	warning, err := Ensure(t.Context(), cs)
	if err != nil {
		t.Fatal(err)
	}
	return warning
}

func policyMax(t *testing.T, cs kubernetes.Interface) string {
	t.Helper()
	p, err := cs.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(t.Context(), k8sutil.UserCertPolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Spec.Variables {
		if v.Name == "max" {
			return v.Expression
		}
	}
	t.Fatalf("policy has no max variable: %+v", p.Spec.Variables)
	return ""
}

func setMax(t *testing.T, cs kubernetes.Interface, v string) {
	t.Helper()
	cms := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	cm, err := cms.Get(t.Context(), k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cm.Data = map[string]string{k8sutil.UserCertMaxKey: v}
	if v == "" {
		cm.Data = nil
	}
	if _, err := cms.Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureCreatesTheConfigMapPolicyAndBinding(t *testing.T) {
	cs := fake.NewClientset()
	if w := ensure(t, cs); w != "" {
		t.Errorf("warning = %q, want none", w)
	}
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(t.Context(), k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := cm.Data[k8sutil.UserCertMaxKey]; got != "2592000" {
		t.Errorf("%s = %q, want 2592000", k8sutil.UserCertMaxKey, got)
	}
	if got := policyMax(t, cs); got != "2592000" {
		t.Errorf("policy max = %q, want 2592000", got)
	}
	p, _ := cs.AdmissionregistrationV1().MutatingAdmissionPolicies().Get(t.Context(), k8sutil.UserCertPolicy, metav1.GetOptions{})
	if p.Spec.ParamKind != nil {
		t.Errorf("policy paramKind = %+v, want none: the apiserver can keep a stale param", p.Spec.ParamKind)
	}
	b, err := cs.AdmissionregistrationV1().MutatingAdmissionPolicyBindings().Get(t.Context(), k8sutil.UserCertPolicy, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Spec.PolicyName != k8sutil.UserCertPolicy || b.Spec.ParamRef != nil {
		t.Errorf("binding spec = %+v, want policy %s and no paramRef", b.Spec, k8sutil.UserCertPolicy)
	}
}

func TestEnsureWritesTheAdminsMaximumAndRestoresEdits(t *testing.T) {
	cs := fake.NewClientset()
	ctx := t.Context()
	ensure(t, cs)
	setMax(t, cs, "604800")
	policies := cs.AdmissionregistrationV1().MutatingAdmissionPolicies()
	p, _ := policies.Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	p.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
	if _, err := policies.Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	bindings := cs.AdmissionregistrationV1().MutatingAdmissionPolicyBindings()
	b, _ := bindings.Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	b.Spec.ParamRef = &admissionregistrationv1.ParamRef{Name: "elsewhere"}
	if _, err := bindings.Update(ctx, b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if w := ensure(t, cs); w != "" {
		t.Errorf("warning = %q, want none", w)
	}
	cm, _ := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if got := cm.Data[k8sutil.UserCertMaxKey]; got != "604800" {
		t.Errorf("admin's %s = %q after Ensure, want 604800 kept", k8sutil.UserCertMaxKey, got)
	}
	if got := policyMax(t, cs); got != "604800" {
		t.Errorf("policy max = %q, want the admin's 604800", got)
	}
	p, _ = policies.Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	if ptr.Deref(p.Spec.FailurePolicy, "") != admissionregistrationv1.Fail {
		t.Errorf("policy failurePolicy = %v, want Fail restored", ptr.Deref(p.Spec.FailurePolicy, ""))
	}
	b, _ = bindings.Get(ctx, k8sutil.UserCertPolicy, metav1.GetOptions{})
	if b.Spec.ParamRef != nil {
		t.Errorf("binding paramRef = %+v, want it removed", b.Spec.ParamRef)
	}
}

func TestEnsureKeepsTheCurrentMaximumForABadValue(t *testing.T) {
	for _, bad := range []string{"300", "2147483648", "thirty days", ""} {
		t.Run(bad, func(t *testing.T) {
			cs := fake.NewClientset()
			ensure(t, cs)
			setMax(t, cs, "604800")
			ensure(t, cs)
			setMax(t, cs, bad)
			w := ensure(t, cs)
			want := `kube-system/stratum-user-certificates maxExpirationSeconds is "` + bad +
				`", want whole seconds from 600 to 2147483647; user certificates stay capped at 604800 seconds`
			if bad == "" {
				want = "kube-system/stratum-user-certificates has no maxExpirationSeconds; user certificates stay capped at 604800 seconds"
			}
			if w != want {
				t.Errorf("warning = %q, want %q", w, want)
			}
			if got := policyMax(t, cs); got != "604800" {
				t.Errorf("policy max = %q, want the last good 604800", got)
			}
		})
	}
}

func TestEnsureKeepsAMaximumAnotherControlPlaneWroteMeanwhile(t *testing.T) {
	gvr := admissionregistrationv1.SchemeGroupVersion.WithResource("mutatingadmissionpolicies")
	stored := func(t *testing.T, cs *fake.Clientset) *admissionregistrationv1.MutatingAdmissionPolicy {
		t.Helper()
		o, err := cs.Tracker().Get(gvr, "", k8sutil.UserCertPolicy)
		if err != nil {
			t.Fatal(err)
		}
		return o.(*admissionregistrationv1.MutatingAdmissionPolicy).DeepCopy()
	}
	otherWrites := func(t *testing.T, cs *fake.Clientset, max string) {
		t.Helper()
		p := stored(t, cs)
		p.Spec.Variables[maxIndex(p)].Expression = max
		if err := cs.Tracker().Update(gvr, p, ""); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T) *fake.Clientset {
		t.Helper()
		cs := fake.NewClientset()
		ensure(t, cs)
		setMax(t, cs, "604800")
		ensure(t, cs)
		setMax(t, cs, "thirty days")
		return cs
	}

	t.Run("after this one read the policy", func(t *testing.T) {
		cs := start(t)
		var reads int
		cs.PrependReactor("get", "mutatingadmissionpolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
			if reads++; reads > 1 {
				return false, nil, nil
			}
			p := stored(t, cs)
			otherWrites(t, cs, "86400")
			return true, p, nil
		})
		ensure(t, cs)
		if got := stored(t, cs).Spec.Variables[maxIndex(stored(t, cs))].Expression; got != "86400" {
			t.Errorf("policy max = %q, want the other control plane's 86400 kept", got)
		}
	})

	t.Run("as this one restores an edited policy", func(t *testing.T) {
		cs := start(t)
		p := stored(t, cs)
		p.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
		if err := cs.Tracker().Update(gvr, p, ""); err != nil {
			t.Fatal(err)
		}
		var writes int
		cs.PrependReactor("update", "mutatingadmissionpolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
			if writes++; writes > 1 {
				return false, nil, nil
			}
			otherWrites(t, cs, "86400")
			return true, nil, apierrors.NewConflict(gvr.GroupResource(), k8sutil.UserCertPolicy, errors.New("changed"))
		})
		if w := ensure(t, cs); !strings.HasSuffix(w, "stay capped at 86400 seconds") {
			t.Errorf("warning = %q, want the maximum actually kept, 86400", w)
		}
		got := stored(t, cs)
		if max := got.Spec.Variables[maxIndex(got)].Expression; max != "86400" {
			t.Errorf("policy max = %q, want the other control plane's 86400 kept", max)
		}
		if ptr.Deref(got.Spec.FailurePolicy, "") != admissionregistrationv1.Fail {
			t.Errorf("policy failurePolicy = %v, want Fail restored", ptr.Deref(got.Spec.FailurePolicy, ""))
		}
	})
}

func TestEnsureUsesTheDefaultForABadValueWithNoPolicyYet(t *testing.T) {
	cs := fake.NewClientset()
	ensure(t, cs)
	setMax(t, cs, "thirty days")
	if err := cs.AdmissionregistrationV1().MutatingAdmissionPolicies().Delete(t.Context(), k8sutil.UserCertPolicy, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if w := ensure(t, cs); !strings.HasSuffix(w, "stay capped at 2592000 seconds") {
		t.Errorf("warning = %q, want the default named", w)
	}
	if got := policyMax(t, cs); got != "2592000" {
		t.Errorf("policy max = %q, want the default", got)
	}
}

func TestEnsureRecreatesADeletedConfigMapWithTheDefault(t *testing.T) {
	cs := fake.NewClientset()
	ensure(t, cs)
	setMax(t, cs, "604800")
	ensure(t, cs)
	if err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(t.Context(), k8sutil.UserCertConfigMap, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	ensure(t, cs)
	cm, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(t.Context(), k8sutil.UserCertConfigMap, metav1.GetOptions{})
	if err != nil || cm.Data[k8sutil.UserCertMaxKey] != "2592000" {
		t.Errorf("recreated ConfigMap = %+v, %v; want the default", cm, err)
	}
	if got := policyMax(t, cs); got != "2592000" {
		t.Errorf("policy max = %q, want the default", got)
	}
}

func TestEnsureReportsEachFailedCall(t *testing.T) {
	fail := func(cs *fake.Clientset, verb, resource string) {
		cs.PrependReactor(verb, resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver down")
		})
	}
	for _, tc := range []struct {
		verb, resource, want string
		existing             bool
		bad                  bool
	}{
		{"get", "configmaps", "read kube-system/stratum-user-certificates", false, false},
		{"create", "configmaps", "read kube-system/stratum-user-certificates", false, false},
		{"create", "mutatingadmissionpolicies", "create the stratum-user-cert-lifetime policy", false, false},
		{"create", "mutatingadmissionpolicybindings", "create the stratum-user-cert-lifetime binding", false, false},
		{"get", "mutatingadmissionpolicies", "restore the stratum-user-cert-lifetime policy", true, false},
		{"get", "mutatingadmissionpolicybindings", "restore the stratum-user-cert-lifetime binding", true, false},
		{"get", "mutatingadmissionpolicies", "restore the stratum-user-cert-lifetime policy", true, true},
	} {
		cs := fake.NewClientset()
		if tc.existing {
			ensure(t, cs)
		}
		if tc.bad {
			setMax(t, cs, "thirty days")
		}
		fail(cs, tc.verb, tc.resource)
		if _, err := Ensure(context.Background(), cs); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "apiserver down") {
			t.Errorf("%s %s failing: Ensure = %v, want %q wrapping the cause", tc.verb, tc.resource, err, tc.want)
		}
	}
}
