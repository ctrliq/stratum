package addons

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"

	"github.com/ctrliq/stratum/internal/k8sutil"
)

func renderedDeployment(t *testing.T, manifest []byte, name string) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	o := findObject(t, decodeAll(t, manifest), "Deployment", name)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, dep); err != nil {
		t.Fatalf("decode the %s Deployment: %v", name, err)
	}
	return dep
}

// TestPrivilegedAddonsRunOnlyOnControlPlanes: root on a node holds the
// credentials of every pod there, and those of these three amount to
// cluster-admin. They must also fit a control plane that is tainted, since no
// other node takes them.
func TestPrivilegedAddonsRunOnlyOnControlPlanes(t *testing.T) {
	for name, manifest := range map[string][]byte{
		"cilium-operator":        RenderCiliumStaged(CiliumSettings{}),
		"local-path-provisioner": RenderLocalPath(),
		DashboardName:            RenderDashboard(DashboardSettings{NodePort: DefaultDashboardPort, TokenSecrets: true}),
	} {
		t.Run(name, func(t *testing.T) {
			spec := renderedDeployment(t, manifest, name).Spec.Template.Spec
			if got := spec.NodeSelector[k8sutil.ControlPlaneLabel]; got != "true" {
				t.Errorf("nodeSelector %v does not select %s=true, so the pod can run on a worker", spec.NodeSelector, k8sutil.ControlPlaneLabel)
			}
			for _, taint := range []corev1.Taint{
				{Key: k8sutil.KubernetesControlPlaneLabel, Effect: corev1.TaintEffectNoSchedule},
				{Key: k8sutil.KubernetesControlPlaneLabel, Value: "true", Effect: corev1.TaintEffectNoSchedule},
				{Key: k8sutil.KubernetesControlPlaneLabel, Effect: corev1.TaintEffectNoExecute},
			} {
				tolerated := false
				for _, tol := range spec.Tolerations {
					tolerated = tolerated || tol.ToleratesTaint(klog.Background(), &taint, false)
				}
				if !tolerated {
					t.Errorf("tolerations %v do not tolerate %s, so the pod runs nowhere when every control plane carries it",
						spec.Tolerations, taint.ToString())
				}
			}
		})
	}
}

// TestLocalPathHelperPodsHoldNoRights: a helper pod runs on the node of its
// volume, a worker included. The provisioner gives it the account named by
// SERVICE_ACCOUNT_NAME, by default its own, and refuses a helper pod template
// that names one.
func TestLocalPathHelperPodsHoldNoRights(t *testing.T) {
	m := RenderLocalPath()
	pod := renderedDeployment(t, m, "local-path-provisioner").Spec.Template.Spec
	account := ""
	for _, e := range pod.Containers[0].Env {
		if e.Name == "SERVICE_ACCOUNT_NAME" {
			account = e.Value
		}
	}
	if account != "default" {
		t.Errorf("SERVICE_ACCOUNT_NAME is %q, want default: helper pods must not run as %s", account, pod.ServiceAccountName)
	}
	for _, o := range decodeAll(t, m) {
		if k := o.GetKind(); k != "RoleBinding" && k != "ClusterRoleBinding" {
			continue
		}
		subjects, _ := o.Object["subjects"].([]any)
		for _, s := range subjects {
			if s, ok := s.(map[string]any); ok && s["name"] == account {
				t.Errorf("%s %s grants rights to the helper pods' account %q", o.GetKind(), o.GetName(), account)
			}
		}
	}

	data, _ := findObject(t, decodeAll(t, m), "ConfigMap", "local-path-config").Object["data"].(map[string]any)
	template, _ := data["helperPod.yaml"].(string)
	var helper corev1.Pod
	if err := yaml.UnmarshalStrict([]byte(template), &helper); err != nil {
		t.Fatalf("decode helperPod.yaml: %v", err)
	}
	if v := helper.Spec.AutomountServiceAccountToken; v == nil || *v {
		t.Error("helperPod.yaml does not set automountServiceAccountToken: false")
	}
	if helper.Spec.ServiceAccountName != "" {
		t.Errorf("helperPod.yaml sets serviceAccountName %q, which the provisioner refuses", helper.Spec.ServiceAccountName)
	}
}
