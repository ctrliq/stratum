package winnet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
)

// adapter is a host network adapter and the subnets its addresses are in.
type adapter struct {
	Name     string
	Prefixes []netip.Prefix
}

// adapterWith finds the adapter that carries ip, and the subnet ip is in.
func adapterWith(adapters []adapter, ip netip.Addr) (adapter, netip.Prefix, bool) {
	for _, a := range adapters {
		for _, p := range a.Prefixes {
			if p.Addr() == ip {
				return a, p.Masked(), true
			}
		}
	}
	return adapter{}, netip.Prefix{}, false
}

// systemAdapters lists the host's adapters.
func systemAdapters() ([]adapter, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []adapter
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		a := adapter{Name: ifc.Name}
		for _, addr := range addrs {
			n, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(n.IP)
			if !ok {
				continue
			}
			ones, _ := n.Mask.Size()
			if ip = ip.Unmap(); ip.Is4() {
				a.Prefixes = append(a.Prefixes, netip.PrefixFrom(ip, ones))
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// node is the host the network is built on, with what a test replaces.
type node struct {
	hns      hns
	adapters func() ([]adapter, error)
	// forward turns IPv4 forwarding on for the named adapter.
	forward func(adapter string) error
	// write replaces a file atomically.
	write func(path string, data []byte) error
	// settle is how long an adapter is waited for after the service was asked
	// for it, and poll how often it is looked for.
	settle, poll time.Duration
	out          io.Writer
}

// Settings are what the node's pod network is built from, beside the pod
// range the cluster gives the node.
type Settings struct {
	// NodeName is the name the node registered under and NodeIP its address.
	NodeName string
	NodeIP   netip.Addr
	// ClusterPodCIDR and ServiceCIDR are the cluster's IPv4 ranges.
	ClusterPodCIDR, ServiceCIDR string
	// DNSIP is the cluster DNS Service's address and ClusterDomain the
	// cluster's DNS domain.
	DNSIP, ClusterDomain string
	// ConfPath is where the CNI configuration is written.
	ConfPath string
}

// virtualAdapterPrefix opens the name of the adapter the service gives the
// host on a virtual switch.
const virtualAdapterPrefix = "vEthernet ("

// setup builds the pod network for podCIDR, or finds it built: the network,
// the host's endpoint on it, forwarding between the two, and last the CNI
// configuration, whose presence is what tells the kubelet the node's network
// is ready. Every step leaves alone what is already as it should be, so a
// restart changes nothing under running pods.
func (n node) setup(ctx context.Context, s Settings, podCIDR netip.Prefix) error {
	network := Network{PodCIDR: podCIDR, ClusterPodCIDR: s.ClusterPodCIDR, ServiceCIDR: s.ServiceCIDR,
		NodeIP: s.NodeIP, DNSIP: s.DNSIP, ClusterDomain: s.ClusterDomain}
	adapters, err := n.adapters()
	if err != nil {
		return fmt.Errorf("list the network adapters: %w", err)
	}
	uplink, nodeNetwork, ok := adapterWith(adapters, s.NodeIP)
	if !ok {
		return fmt.Errorf("no network adapter carries the node IP %s", s.NodeIP)
	}
	network.NodeNetwork = nodeNetwork
	if err := network.check(); err != nil {
		return err
	}

	want := hnsNetwork{Name: NetworkName, Type: l2Bridge, Subnets: []hnsSubnet{{
		AddressPrefix: podCIDR.Masked().String(), GatewayAddress: network.Gateway().String(),
	}}}
	hnsNet, found, removed, err := findNetwork(n.hns, want)
	if err != nil {
		return fmt.Errorf("create the %s pod network for %s: %w", NetworkName, podCIDR, err)
	}
	// Removing the network of another pod range takes its virtual switch
	// with it, and the node IP goes back to the adapter the switch was on:
	// the new network is built on that adapter, once the address is there.
	if removed {
		if uplink, err = n.waitUplink(ctx, s.NodeIP); err != nil {
			return fmt.Errorf("the node IP did not come back after the %s network of another pod range was removed: %w", NetworkName, err)
		}
	}
	// Creating the network moves the node IP from the adapter it was built on
	// to the virtual switch's, and the host is off the network until it is
	// there.
	moved := ""
	if !found {
		// The bridge is built on the adapter that carries the node IP, named
		// so that a host with several does not get it on another. Once a
		// virtual switch holds that adapter the address is on the switch's
		// own, which is not one to build on.
		if !strings.HasPrefix(uplink.Name, virtualAdapterPrefix) {
			want.NetworkAdapterName = uplink.Name
		}
		if hnsNet, err = createNetwork(n.hns, want); err != nil {
			return fmt.Errorf("create the %s pod network for %s: %w", NetworkName, podCIDR, err)
		}
		fmt.Fprintf(n.out, "stratum: created the %s pod network for %s\n", NetworkName, podCIDR)
		moved = want.NetworkAdapterName
	}
	uplink, _, err = n.waitAdapter(ctx, s.NodeIP, moved)
	if err != nil {
		return fmt.Errorf("the node IP did not come back after the pod network was created: %w", err)
	}

	hostIP := network.HostEndpoint()
	endpoint, err := ensureHostEndpoint(n.hns, hnsEndpoint{Name: hostEndpointName, VirtualNetwork: hnsNet.ID,
		IPAddress: hostIP.String(), GatewayAddress: "0.0.0.0"})
	if err != nil {
		return fmt.Errorf("create the host's endpoint %s on the pod network: %w", hostEndpointName, err)
	}
	if adapters, err = n.adapters(); err != nil {
		return fmt.Errorf("list the network adapters: %w", err)
	}
	var attachErr error
	if _, _, attached := adapterWith(adapters, hostIP); !attached {
		attachErr = attachToHost(n.hns, endpoint)
	}
	bridge, _, err := n.waitAdapter(ctx, hostIP, "")
	if err != nil {
		if attachErr != nil {
			err = attachErr
		}
		return fmt.Errorf("attach the endpoint %s to the host: %w", hostEndpointName, err)
	}

	// The host routes between the node network and the pods' bridge.
	for _, a := range []string{uplink.Name, bridge.Name} {
		if err := n.forward(a); err != nil {
			return fmt.Errorf("turn on IPv4 forwarding for %q: %w", a, err)
		}
	}

	conf, err := RenderCNIConfig(network)
	if err != nil {
		return err
	}
	if prev, err := os.ReadFile(s.ConfPath); err == nil && bytes.Equal(prev, conf) {
		return nil
	}
	if err := n.write(s.ConfPath, conf); err != nil {
		return fmt.Errorf("write the CNI configuration: %w", err)
	}
	fmt.Fprintf(n.out, "stratum: wrote the CNI configuration %s\n", s.ConfPath)
	return nil
}

// waitAdapter waits for an adapter to carry ip. With leaving set, it waits
// for ip to move off the adapter of that name; if it is still there when the
// wait ends, that adapter is the answer.
func (n node) waitAdapter(ctx context.Context, ip netip.Addr, leaving string) (adapter, netip.Prefix, error) {
	return n.waitFor(ctx, ip, func(a adapter, late bool) bool { return leaving == "" || a.Name != leaving || late })
}

// waitUplink waits for ip to be on an adapter that is not a virtual switch's:
// one a network can be built on.
func (n node) waitUplink(ctx context.Context, ip netip.Addr) (adapter, error) {
	a, _, err := n.waitFor(ctx, ip, func(a adapter, _ bool) bool { return !strings.HasPrefix(a.Name, virtualAdapterPrefix) })
	return a, err
}

// waitFor waits for an adapter that carries ip and that accept takes. late
// tells accept that the wait has run out.
func (n node) waitFor(ctx context.Context, ip netip.Addr, accept func(a adapter, late bool) bool) (adapter, netip.Prefix, error) {
	deadline := time.Now().Add(n.settle)
	for {
		adapters, err := n.adapters()
		late := !time.Now().Before(deadline)
		if err == nil {
			a, p, ok := adapterWith(adapters, ip)
			switch {
			case ok && accept(a, late):
				return a, p, nil
			case ok:
				err = fmt.Errorf("%s is still on the adapter %q after %v", ip, a.Name, n.settle)
			default:
				err = fmt.Errorf("no network adapter carries %s after %v", ip, n.settle)
			}
		}
		if late {
			return adapter{}, netip.Prefix{}, err
		}
		select {
		case <-ctx.Done():
			return adapter{}, netip.Prefix{}, ctx.Err()
		case <-time.After(n.poll):
		}
	}
}

// podCIDRNotice is how often the wait for the node's pod range says it is
// still waiting.
const podCIDRNotice = 30 * time.Second

// waitPodCIDR waits for the cluster to give the node its pod range, which the
// controller manager does once the kubelet has registered the Node. get
// returns the Node's spec.podCIDR, empty while it has none.
func waitPodCIDR(ctx context.Context, get func(context.Context) (string, error), nodeName string, poll time.Duration, out io.Writer) (netip.Prefix, error) {
	var said time.Time
	for {
		cidr, err := get(ctx)
		if err == nil && cidr != "" {
			p, perr := netip.ParsePrefix(cidr)
			if perr != nil {
				return netip.Prefix{}, fmt.Errorf("node %s has the pod range %q: %w", nodeName, cidr, perr)
			}
			return p, nil
		}
		if time.Since(said) >= podCIDRNotice {
			why := "the cluster has not given it one yet"
			if err != nil {
				why = err.Error()
			}
			fmt.Fprintf(out, "stratum: waiting for node %s to register and get its pod range, which its pod network is built on (%s)\n", nodeName, why)
			said = time.Now()
		}
		select {
		case <-ctx.Done():
			return netip.Prefix{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}
