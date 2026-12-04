package certs

import (
	"context"
	"fmt"

	"k8s.io/client-go/kubernetes"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/pki"
)

// EtcdAcceptsRootClients lists each control plane whose etcd may accept a root-signed client certificate.
func EtcdAcceptsRootClients(ctx context.Context, cs kubernetes.Interface) ([]string, error) {
	me, err := host.NodeName()
	if err != nil {
		return nil, err
	}
	nodes, err := etcdMigrationNodes(ctx, cs, me)
	if err != nil {
		return nil, err
	}
	if err := etcdMembersAreMigrationNodes(ctx, cs, nodes); err != nil {
		return nil, err
	}
	var open []string
	for _, n := range nodes {
		t := probeEtcdTrust(n.IP)
		if s := t.State(); s != pki.EtcdStateMigrated {
			if t.Err != nil {
				s += ": " + t.Err.Error()
			}
			open = append(open, fmt.Sprintf("%s (%s)", n.Name, s))
		}
	}
	return open, nil
}

// CARotationInProgress describes a CA rotation this node or the cluster has not finished, or is "".
func CARotationInProgress(ctx context.Context, cs kubernetes.Interface) (string, error) {
	if phase := RotationPhase(); phase != "idle" {
		return "this node is in phase " + phase, nil
	}
	unfinished, err := unfinishedCARotation(ctx, cs)
	if err != nil {
		return "", fmt.Errorf("read the cluster's CA rotation state: %w", err)
	}
	if unfinished {
		return "the cluster's CA rotation is not complete", nil
	}
	return "", nil
}
