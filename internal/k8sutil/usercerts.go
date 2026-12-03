package k8sutil

import (
	"fmt"
	"math"
	"strconv"
)

const (
	// UserCertConfigMap in kube-system holds the longest lifetime the apiserver signs a user certificate for.
	UserCertConfigMap = "stratum-user-certificates"
	// UserCertMaxKey is UserCertConfigMap's key: whole seconds.
	UserCertMaxKey            = "maxExpirationSeconds"
	DefaultUserCertMaxSeconds = 30 * 24 * 60 * 60
	// UserCertMinSeconds is the shortest lifetime the CSR API accepts.
	UserCertMinSeconds = 600
	// UserCertPolicy names the admission policy and binding that cap user certificates.
	UserCertPolicy = "stratum-user-cert-lifetime"
)

// ParseUserCertMax parses a UserCertMaxKey value.
func ParseUserCertMax(s string) (int32, error) {
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n < UserCertMinSeconds {
		return 0, fmt.Errorf("%s is %q, want whole seconds from %d to %d", UserCertMaxKey, s, UserCertMinSeconds, math.MaxInt32)
	}
	return int32(n), nil
}
