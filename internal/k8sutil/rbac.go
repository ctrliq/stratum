package k8sutil

import "k8s.io/apimachinery/pkg/runtime"

// RBAC is every Role and binding this package writes, as it writes them.
func RBAC() []runtime.Object {
	return []runtime.Object{
		wantClusterAdminsBinding(),
		wantKubeletAPIAdminBinding(),
		wantNodeClientAutoApproveBinding(),
		wantKubeVipRole(),
		wantKubeVipRoleBinding(),
	}
}
