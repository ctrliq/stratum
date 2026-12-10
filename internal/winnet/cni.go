// Package winnet gives a Windows worker its pod network. Cilium has no
// Windows dataplane, so the node bridges its pods onto the node network
// itself: a Host Networking Service network of type L2Bridge over the node's
// pod range, a host endpoint that is the pods' gateway, and a configuration
// for the win-bridge CNI plugin. kube-proxy serves Services on that network,
// and internal/noderoutes keeps the routes between the nodes.
//
// The files without a _windows suffix hold what can be tested on any host:
// the rendering, and the steps over a Host Networking Service that a test
// replaces.
package winnet

import (
	"encoding/json"
	"fmt"
	"net/netip"
)

// NetworkName names the node's Host Networking Service network. The CNI
// configuration and kube-proxy find the network by it.
const NetworkName = "stratum"

// hostEndpointName names the host's endpoint on the network, by the name the
// Kubernetes Windows tooling gives it.
const hostEndpointName = "cbr0"

// CNIConfFile is the CNI configuration's file name in
// version.WindowsCNIConfDir.
const CNIConfFile = "10-stratum.conf"

// Network is one Windows node's pod network.
type Network struct {
	// PodCIDR is the node's own pod range, the Node's spec.podCIDR.
	PodCIDR netip.Prefix
	// ClusterPodCIDR and ServiceCIDR are the cluster's IPv4 pod and service
	// ranges.
	ClusterPodCIDR, ServiceCIDR string
	// NodeIP is the node's address, and NodeNetwork the subnet it is in.
	NodeIP      netip.Addr
	NodeNetwork netip.Prefix
	// DNSIP is the cluster DNS Service's address and ClusterDomain the
	// cluster's DNS domain.
	DNSIP, ClusterDomain string
}

// Gateway is the first address of the pod range, which the network answers on
// as its gateway. HostEndpoint is the second, the host's own address on the
// network: pods send what leaves the node through it.
func (n Network) Gateway() netip.Addr      { return n.PodCIDR.Masked().Addr().Next() }
func (n Network) HostEndpoint() netip.Addr { return n.Gateway().Next() }

// check refuses a network the bridge cannot be built on.
func (n Network) check() error {
	switch {
	case !n.PodCIDR.IsValid() || !n.PodCIDR.Addr().Is4():
		return fmt.Errorf("the node's pod range %q is not an IPv4 range", n.PodCIDR)
	case n.PodCIDR.Bits() > 29:
		return fmt.Errorf("the node's pod range %s has no room for a gateway, the host and a pod", n.PodCIDR)
	case !n.NodeIP.Is4():
		return fmt.Errorf("the node IP %q is not an IPv4 address", n.NodeIP)
	case !n.NodeNetwork.IsValid():
		return fmt.Errorf("the node network of %s is not known", n.NodeIP)
	}
	for name, cidr := range map[string]string{"pod": n.ClusterPodCIDR, "service": n.ServiceCIDR} {
		if p, err := netip.ParsePrefix(cidr); err != nil || !p.Addr().Is4() {
			return fmt.Errorf("the cluster's %s range %q is not an IPv4 range", name, cidr)
		}
	}
	if _, err := netip.ParseAddr(n.DNSIP); err != nil {
		return fmt.Errorf("the cluster DNS address %q is not an IP address", n.DNSIP)
	}
	return nil
}

// The win-bridge configuration, in the plugin's own field names.
type (
	cniConf struct {
		CNIVersion   string          `json:"cniVersion"`
		Name         string          `json:"name"`
		Type         string          `json:"type"`
		APIVersion   int             `json:"apiVersion"`
		Capabilities map[string]bool `json:"capabilities"`
		IPAM         cniIPAM         `json:"ipam"`
		DNS          cniDNS          `json:"dns"`
		Policies     []cniPolicy     `json:"policies"`
	}
	cniIPAM struct {
		Type       string     `json:"type"`
		Subnet     string     `json:"subnet"`
		RangeStart string     `json:"rangeStart"`
		Routes     []cniRoute `json:"routes"`
	}
	cniRoute struct {
		GW string `json:"GW"`
	}
	cniDNS struct {
		Nameservers []string `json:"Nameservers"`
		Search      []string `json:"Search"`
	}
	cniPolicy struct {
		Name  string         `json:"name"`
		Value cniPolicyValue `json:"value"`
	}
	cniPolicyValue struct {
		Type     string         `json:"Type"`
		Settings map[string]any `json:"Settings"`
	}
)

// RenderCNIConfig renders the win-bridge configuration of n. A pod's traffic
// to another pod, a Service or a node keeps the pod's address: the three
// ranges are excepted from outbound NAT, and anything else leaves as the
// node. Traffic to a Service and to the node itself is sent through the host,
// where kube-proxy's load balancer and the host's own stack answer it.
//
// Pod addresses start after the host endpoint's: host-local keeps only the
// gateway back by itself, and would give the host's address to the node's
// first pod.
func RenderCNIConfig(n Network) ([]byte, error) {
	if err := n.check(); err != nil {
		return nil, err
	}
	endpointPolicy := func(typ string, settings map[string]any) cniPolicy {
		return cniPolicy{Name: "EndpointPolicy", Value: cniPolicyValue{Type: typ, Settings: settings}}
	}
	conf := cniConf{
		CNIVersion:   "0.2.0",
		Name:         NetworkName,
		Type:         "win-bridge",
		APIVersion:   2,
		Capabilities: map[string]bool{"portMappings": true, "dns": true},
		IPAM: cniIPAM{
			Type:       "host-local",
			Subnet:     n.PodCIDR.Masked().String(),
			RangeStart: n.HostEndpoint().Next().String(),
			Routes:     []cniRoute{{GW: n.HostEndpoint().String()}},
		},
		DNS: cniDNS{Nameservers: []string{n.DNSIP}, Search: []string{"svc." + n.ClusterDomain}},
		Policies: []cniPolicy{
			endpointPolicy("OutBoundNAT", map[string]any{
				"Exceptions": []string{n.ClusterPodCIDR, n.ServiceCIDR, n.NodeNetwork.Masked().String()},
			}),
			endpointPolicy("SDNRoute", map[string]any{"DestinationPrefix": n.ServiceCIDR, "NeedEncap": true}),
			endpointPolicy("SDNRoute", map[string]any{
				"DestinationPrefix": netip.PrefixFrom(n.NodeIP, n.NodeIP.BitLen()).String(), "NeedEncap": true,
			}),
		},
	}
	b, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
