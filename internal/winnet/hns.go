package winnet

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
)

// hns is the Host Networking Service's request interface: a method, a path
// and a JSON document in, the JSON of the answer out. A Windows node's is
// vmcompute.dll's HNSCall.
type hns interface {
	call(method, path, request string) (json.RawMessage, error)
}

// decodeResponse reads the envelope the service wraps every answer in.
func decodeResponse(method, path, response string) (json.RawMessage, error) {
	var r struct {
		Success bool
		Error   string
		Output  json.RawMessage
	}
	if err := json.Unmarshal([]byte(response), &r); err != nil {
		return nil, fmt.Errorf("HNS %s %s: read the answer: %w", method, path, err)
	}
	if !r.Success {
		return nil, fmt.Errorf("HNS %s %s: %s", method, path, r.Error)
	}
	return r.Output, nil
}

// The service's network and endpoint documents, with the fields this package
// reads or sets.
type (
	hnsNetwork struct {
		ID                 string      `json:"ID,omitempty"`
		Name               string      `json:",omitempty"`
		Type               string      `json:",omitempty"`
		NetworkAdapterName string      `json:",omitempty"`
		Subnets            []hnsSubnet `json:",omitempty"`
	}
	hnsSubnet struct {
		AddressPrefix  string `json:",omitempty"`
		GatewayAddress string `json:",omitempty"`
	}
	hnsEndpoint struct {
		ID             string `json:"ID,omitempty"`
		Name           string `json:",omitempty"`
		VirtualNetwork string `json:",omitempty"`
		IPAddress      string `json:",omitempty"`
		GatewayAddress string `json:",omitempty"`
	}
	// hnsHostAttach asks for an endpoint to be given a network adapter in a
	// host network compartment.
	hnsHostAttach struct {
		SystemType    string `json:"SystemType"`
		CompartmentID uint16 `json:"CompartmentId"`
	}
)

const (
	l2Bridge = "L2Bridge"
	// hostCompartment is the host's default network compartment.
	hostCompartment = 1
)

// request sends doc, when there is one, and decodes the answer into out, when
// that is wanted.
func request(h hns, method, path string, doc, out any) error {
	body := ""
	if doc != nil {
		b, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		body = string(b)
	}
	raw, err := h.call(method, path, body)
	if err != nil {
		return err
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("HNS %s %s: read the answer: %w", method, path, err)
	}
	return nil
}

// networkMatches reports whether have is the network want describes: an
// L2Bridge over the same range with the same gateway.
func networkMatches(have, want hnsNetwork) bool {
	return have.Type == want.Type && len(have.Subnets) == 1 &&
		sameCIDR(have.Subnets[0].AddressPrefix, want.Subnets[0].AddressPrefix) &&
		have.Subnets[0].GatewayAddress == want.Subnets[0].GatewayAddress
}

func sameCIDR(a, b string) bool {
	pa, errA := netip.ParsePrefix(a)
	pb, errB := netip.ParsePrefix(b)
	return errA == nil && errB == nil && pa.Masked() == pb.Masked()
}

// findNetwork returns the network named as want is, when the host has it.
// One of that name that is not what want describes was made for a pod range
// the node no longer has, and is removed: removed then says so.
func findNetwork(h hns, want hnsNetwork) (found hnsNetwork, ok, removed bool, err error) {
	var all []hnsNetwork
	if err := request(h, "GET", "/networks", nil, &all); err != nil {
		return hnsNetwork{}, false, false, err
	}
	for _, n := range all {
		if n.Name != want.Name {
			continue
		}
		if networkMatches(n, want) {
			return n, true, removed, nil
		}
		if err := request(h, "DELETE", "/networks/"+n.ID, nil, nil); err != nil {
			return hnsNetwork{}, false, removed, fmt.Errorf("remove the %s network of another pod range: %w", n.Name, err)
		}
		removed = true
	}
	return hnsNetwork{}, false, removed, nil
}

// createNetwork creates the network want describes.
func createNetwork(h hns, want hnsNetwork) (hnsNetwork, error) {
	var created hnsNetwork
	if err := request(h, "POST", "/networks", want, &created); err != nil {
		return hnsNetwork{}, err
	}
	if created.ID == "" {
		return hnsNetwork{}, fmt.Errorf("HNS created the %s network without naming its ID", want.Name)
	}
	return created, nil
}

// ensureHostEndpoint returns the host's endpoint on the network, creating it
// when the host has none. One of its name on another network, or at another
// address, belongs to a network that was replaced, and is replaced with it.
func ensureHostEndpoint(h hns, want hnsEndpoint) (hnsEndpoint, error) {
	var all []hnsEndpoint
	if err := request(h, "GET", "/endpoints", nil, &all); err != nil {
		return hnsEndpoint{}, err
	}
	for _, e := range all {
		if e.Name != want.Name {
			continue
		}
		// HNS names a network's ID in upper case on the network and in
		// lower case on its endpoints.
		if strings.EqualFold(e.VirtualNetwork, want.VirtualNetwork) && e.IPAddress == want.IPAddress {
			return e, nil
		}
		if err := request(h, "DELETE", "/endpoints/"+e.ID, nil, nil); err != nil {
			return hnsEndpoint{}, fmt.Errorf("remove the %s endpoint of another network: %w", e.Name, err)
		}
	}
	var created hnsEndpoint
	if err := request(h, "POST", "/endpoints", want, &created); err != nil {
		return hnsEndpoint{}, err
	}
	if created.ID == "" {
		return hnsEndpoint{}, fmt.Errorf("HNS created the %s endpoint without naming its ID", want.Name)
	}
	return created, nil
}

// attachToHost gives the endpoint its adapter in the host's compartment.
func attachToHost(h hns, e hnsEndpoint) error {
	return request(h, "POST", "/endpoints/"+e.ID+"/attach", hnsHostAttach{SystemType: "Host", CompartmentID: hostCompartment}, nil)
}

// remove deletes what setup created on the host: the host's endpoint and the
// pod network, each found by the name this package gives it, and nothing
// else. The network takes the endpoints still on it along, and its virtual
// switch, so the node IP goes back to the adapter the network was built on.
// It returns what it deleted.
func remove(h hns) ([]string, error) {
	var removed []string
	var endpoints []hnsEndpoint
	if err := request(h, "GET", "/endpoints", nil, &endpoints); err != nil {
		return nil, err
	}
	for _, e := range endpoints {
		if e.Name != hostEndpointName {
			continue
		}
		if err := request(h, "DELETE", "/endpoints/"+e.ID, nil, nil); err != nil {
			return removed, fmt.Errorf("remove the host's endpoint %s: %w", e.Name, err)
		}
		removed = append(removed, "the host endpoint "+e.Name)
	}
	var networks []hnsNetwork
	if err := request(h, "GET", "/networks", nil, &networks); err != nil {
		return removed, err
	}
	for _, n := range networks {
		if n.Name != NetworkName {
			continue
		}
		if err := request(h, "DELETE", "/networks/"+n.ID, nil, nil); err != nil {
			return removed, fmt.Errorf("remove the %s pod network: %w", n.Name, err)
		}
		removed = append(removed, "the pod network "+n.Name)
	}
	return removed, nil
}
