package k8sutil

// The annotations the operator writes on a bootstrap CSR it leaves pending, so
// `kubectl describe csr` and the waiting worker show which node it asks for and why.
const (
	NodeClientPendingAnnotation     = "stratum.ciq.com/node-client-pending"
	NodeClientPendingCodeAnnotation = "stratum.ciq.com/node-client-pending-code"
	NodeClientRequestedAnnotation   = "stratum.ciq.com/requested-node"
)

// The values of NodeClientPendingCodeAnnotation: why a request waits, as the
// worker picks its advice from it rather than from the free text.
const (
	NodeClientPendingRegistered       = "registered"
	NodeClientPendingClaimedByRequest = "claimed-by-request"
	NodeClientPendingHeldByClaim      = "held-by-claim"
	NodeClientPendingTokenLookup      = "token-lookup"
)
