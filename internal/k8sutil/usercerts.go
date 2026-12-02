package k8sutil

const (
	// UserCertConfigMap in kube-system holds the longest lifetime the apiserver signs a user certificate for.
	UserCertConfigMap = "stratum-user-certificates"
	// UserCertMaxKey is UserCertConfigMap's key: whole seconds.
	UserCertMaxKey            = "maxExpirationSeconds"
	DefaultUserCertMaxSeconds = 30 * 24 * 60 * 60
	// UserCertPolicy names the admission policy and binding that cap user certificates.
	UserCertPolicy = "stratum-user-cert-lifetime"
)
