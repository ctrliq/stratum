package cli

import "github.com/ctrliq/stratum/internal/cluster"

// WithDefaultJoinTaints sets the taints a worker registers with when its join
// names none: no --node-taint, and no spec.node.taints in its config file.
// Each is key[=value]:Effect, as --node-taint takes it. The join saves them
// with the node's state as it saves taints an operator gave, and
// `stratum up --worker --no-default-taints` joins without them. A join that
// names any taint registers with exactly the taints it names. A control plane
// and a worker restart do not read them.
//
// A kubelet applies its taints only when it creates its Node, so a worker
// joining under a name that is still registered does not get them; the
// operator holds that node behind stratum.ciq.com/unverified=true:NoSchedule
// instead, once its certificate request is approved by hand.
//
// A taint that does not parse, a key stratum sets itself, or a key and
// effect given twice fails `stratum up`. A later call replaces an earlier
// one's taints.
func WithDefaultJoinTaints(taints ...string) Option {
	return func(c *rootConfig) {
		c.defaultJoinTaints = append([]string(nil), taints...)
	}
}

// joinDefaultTaints are the default taints this worker join registers with:
// none for a restart, and none when the operator opted out.
func (o runUpOptions) joinDefaultTaints() []string {
	if !o.worker || o.server == "" || o.noDefaultTaints {
		return nil
	}
	return o.defaultJoinTaints
}

func checkDefaultJoinTaints(taints []string) error {
	return cluster.ValidateDefaultJoinTaints(taints)
}
