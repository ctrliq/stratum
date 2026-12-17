package cli

import (
	"context"

	"k8s.io/client-go/rest"

	"github.com/ctrliq/stratum/internal/addons"
	"github.com/ctrliq/stratum/internal/netpol"
	"github.com/ctrliq/stratum/internal/operator"
)

// networkPolicyStack is the engine's own network-policy cluster stack: the
// operator leader reads the cluster's state each pass and renders the
// policies from it, holding the stack until Cilium's policy CRDs and the
// settings ConfigMap are there.
func networkPolicyStack() operator.ClusterStack {
	return operator.ClusterStack{
		Engine: true,
		Name:   addons.NetworkPolicyStack,
		Render: func(ctx context.Context, cfg *rest.Config) (map[string][]byte, error) {
			s, err := netpol.ReadState(ctx, cfg)
			if err != nil {
				return nil, err
			}
			files, hold, err := netpol.Render(s)
			if err != nil {
				return nil, err
			}
			if hold {
				return nil, operator.ErrHoldStack
			}
			return files, nil
		},
	}
}
