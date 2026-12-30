// The addresses a node may have a serving certificate for. A node writes its
// own status, so an address listed there proves nothing: each node's addresses
// are recorded once, in its name claim, which nodes cannot write and which
// outlives the Node.
package operator

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/netcfg"
)

// servingAddressesKey is the claim's record of its node's addresses, space-separated.
const servingAddressesKey = "servingAddresses"

// servingRules are the names and addresses no node may have a serving
// certificate for, whatever it is recorded with.
type servingRules struct {
	vip      netip.Addr // the zero Addr when the cluster has no VIP
	services []netip.Prefix
	domain   string
}

// newServingRules refuses a value it cannot read: an address left out of the
// rules by mistake could be certified for a node.
func newServingRules(vip, serviceCIDR, domain string) (servingRules, error) {
	r := servingRules{domain: strings.ToLower(netcfg.DomainOr(domain))}
	if vip != "" {
		ip, err := netip.ParseAddr(vip)
		if err != nil {
			return servingRules{}, fmt.Errorf("apiserver VIP: %w", err)
		}
		r.vip = ip.Unmap()
	}
	for _, s := range strings.Split(cmp.Or(serviceCIDR, netcfg.Default().ServiceCIDR), ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return servingRules{}, fmt.Errorf("service CIDR: %w", err)
		}
		r.services = append(r.services, p)
	}
	return r, nil
}

// reservedAddress says what ip is when it cannot be a node's own, or "".
func (r servingRules) reservedAddress(ip netip.Addr) string {
	switch {
	case !ip.IsGlobalUnicast():
		return "not an address other hosts can reach a node at"
	case ip == r.vip:
		return "the API server's VIP"
	case slices.ContainsFunc(r.services, func(p netip.Prefix) bool { return p.Contains(ip) }):
		return "in the cluster's Service range"
	}
	return ""
}

// reservedName reports whether clients may know the API server or a Service by
// name. A join token may register a node under any unused name, these included.
func (r servingRules) reservedName(name string) bool {
	name = strings.ToLower(name)
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	return name == "localhost" || name == "kubernetes" || name == "kubernetes.default" ||
		slices.Contains(strings.Split(name, "."), "svc") ||
		name == r.domain || strings.HasSuffix(name, "."+r.domain)
}

// addressBook is what one approval pass knows of the registered nodes'
// addresses.
type addressBook struct {
	nodes map[string]*corev1.Node
	// recorded holds the nodes that have a record; unrecorded says why each
	// other registered node has none.
	recorded   map[string][]netip.Addr
	unrecorded map[string]string
	// owners are the registered nodes each address is recorded for.
	owners map[netip.Addr][]string
}

func (b *addressBook) add(node string, addrs []netip.Addr) {
	b.recorded[node] = addrs
	for _, a := range addrs {
		b.owners[a] = append(b.owners[a], node)
	}
}

// otherOwner is a registered node other than name that ip is recorded for, or "".
func (b *addressBook) otherOwner(ip netip.Addr, name string) string {
	for _, o := range b.owners[ip] {
		if o != name {
			return o
		}
	}
	return ""
}

// recordNodeAddresses records the addresses of every registered node that has
// no record yet, and returns the records of all of them. A record is never
// changed here: an administrator removes it to let a node move.
//
// The claims are read before the Nodes. A record another control plane's
// operator writes in between then reads as missing, which makes its node a
// rival for its addresses rather than nobody.
func recordNodeAddresses(ctx context.Context, cs kubernetes.Interface, rules servingRules) (*addressBook, error) {
	list, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: nodeClientClaimLabel + "=true"})
	if err != nil {
		return nil, fmt.Errorf("list node-name claims: %w", err)
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	claims := map[string]*corev1.ConfigMap{}
	for i := range list.Items {
		if cm := &list.Items[i]; cm.Name == nodeClientClaimName(cm.Data["nodeName"]) {
			claims[cm.Data["nodeName"]] = cm
		}
	}

	b := &addressBook{nodes: map[string]*corev1.Node{}, recorded: map[string][]netip.Addr{},
		unrecorded: map[string]string{}, owners: map[netip.Addr][]string{}}
	candidates := map[string][]netip.Addr{}
	rivals := map[netip.Addr][]string{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		b.nodes[n.Name] = n
		claim := claims[n.Name]
		if claim != nil {
			if raw, ok := claim.Data[servingAddressesKey]; ok {
				b.add(n.Name, parseAddresses(strings.Fields(raw)))
				continue
			}
		}
		addrs, why := rules.recordable(n)
		if why != "" {
			b.unrecorded[n.Name] = why
			continue
		}
		// A node that registered since the claims were read is a rival as well,
		// or another could take its address before its own claim exists.
		for _, a := range addrs {
			rivals[a] = append(rivals[a], n.Name)
		}
		if claim == nil {
			b.unrecorded[n.Name] = "nothing claims its name yet"
			continue
		}
		candidates[n.Name] = addrs
	}

	controlPlane := func(name string) bool { return b.nodes[name].Labels[k8sutil.ControlPlaneLabel] == "true" }
	for name, addrs := range candidates {
		if why := b.contested(name, addrs, rivals, controlPlane); why != "" {
			b.unrecorded[name] = why
			continue
		}
		claim := claims[name].DeepCopy()
		claim.Data[servingAddressesKey] = joinAddresses(addrs)
		if _, err := cs.CoreV1().ConfigMaps(metav1.NamespaceSystem).Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
			b.unrecorded[name] = "its addresses could not be recorded: " + err.Error()
			continue
		}
		log.Printf("stratum-operator: recorded node %s's addresses for its serving certificate: %s", name, claim.Data[servingAddressesKey])
		b.add(name, addrs)
	}
	return b, nil
}

// recordable returns the addresses to record for n, or why there are none. The
// kubelet reports its --node-ip, one address per IP family. A longer list was
// written by something else, and recording it would hand the node every
// address on it.
func (r servingRules) recordable(n *corev1.Node) ([]netip.Addr, string) {
	_, ips := nodeAddresses(n)
	addrs := parseAddresses(ips)
	if len(addrs) == 0 {
		return nil, "it reports no address yet"
	}
	families := map[bool]netip.Addr{}
	for _, a := range addrs {
		if why := r.reservedAddress(a); why != "" {
			return nil, fmt.Sprintf("it reports %s, which is %s", a, why)
		}
		if first, ok := families[a.Is4()]; ok {
			return nil, fmt.Sprintf("it reports both %s and %s, and a node has one address per IP family", first, a)
		}
		families[a.Is4()] = a
	}
	return addrs, ""
}

// contested says why name may not have addrs recorded, or "". Of two nodes
// with no record that report one address, a control plane has it, since only an
// administrator sets that label. Between two others nothing tells the owner
// from a node that lists its address, so neither has it.
func (b *addressBook) contested(name string, addrs []netip.Addr, rivals map[netip.Addr][]string, controlPlane func(string) bool) string {
	for _, a := range addrs {
		if o := b.otherOwner(a, name); o != "" {
			return fmt.Sprintf("it reports %s, which is recorded for node %s", a, o)
		}
		for _, o := range rivals[a] {
			if o != name && (controlPlane(o) || !controlPlane(name)) {
				return fmt.Sprintf("it reports %s, and so does node %s", a, o)
			}
		}
	}
	return ""
}

// parseAddresses gives every spelling of one address the same form and drops
// repeats and anything that is not an address.
func parseAddresses(ips []string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ips {
		if a, err := netip.ParseAddr(s); err == nil && !slices.Contains(out, a.Unmap()) {
			out = append(out, a.Unmap())
		}
	}
	return out
}

func joinAddresses(addrs []netip.Addr) string {
	s := make([]string, len(addrs))
	for i, a := range addrs {
		s[i] = a.String()
	}
	return strings.Join(s, " ")
}

func addrOf(ip net.IP) netip.Addr {
	a, _ := netip.AddrFromSlice(ip)
	return a.Unmap()
}
