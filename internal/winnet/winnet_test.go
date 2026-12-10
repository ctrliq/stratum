package winnet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func testNetwork() Network {
	return Network{
		PodCIDR:        netip.MustParsePrefix("10.245.1.0/24"),
		ClusterPodCIDR: "10.245.0.0/16",
		ServiceCIDR:    "10.96.0.0/12",
		NodeIP:         netip.MustParseAddr("192.168.1.31"),
		NodeNetwork:    netip.MustParsePrefix("192.168.1.0/24"),
		DNSIP:          "10.96.0.10",
		ClusterDomain:  "cluster.local",
	}
}

func TestRenderCNIConfigGolden(t *testing.T) {
	got, err := RenderCNIConfig(testNetwork())
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", CNIConfFile)
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the CNI configuration differs from %s (run with -update after checking it):\n%s", golden, got)
	}
}

// TestRenderCNIConfigIsWhatWinBridgeReads reads the configuration back by the
// keys the plugin and the host-local IPAM plugin read, whose spelling is not
// uniform: the route's gateway and the DNS lists are capitalised.
func TestRenderCNIConfigIsWhatWinBridgeReads(t *testing.T) {
	n := testNetwork()
	n.PodCIDR = netip.MustParsePrefix("10.245.7.9/24")
	n.ClusterDomain = "corp.internal"
	out, err := RenderCNIConfig(n)
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		Name, Type   string
		APIVersion   int `json:"apiVersion"`
		Capabilities map[string]bool
		IPAM         struct {
			Type, Subnet string
			RangeStart   string `json:"rangeStart"`
			Routes       []map[string]string
		}
		DNS      map[string][]string
		Policies []struct {
			Name  string
			Value struct {
				Type     string
				Settings map[string]any
			}
		}
	}
	if err := json.Unmarshal(out, &conf); err != nil {
		t.Fatal(err)
	}
	if conf.Name != NetworkName || conf.Type != "win-bridge" || conf.APIVersion != 2 {
		t.Errorf("name %q, type %q, apiVersion %d", conf.Name, conf.Type, conf.APIVersion)
	}
	if !conf.Capabilities["portMappings"] || !conf.Capabilities["dns"] {
		t.Errorf("capabilities = %v", conf.Capabilities)
	}
	if conf.IPAM.Type != "host-local" || conf.IPAM.Subnet != "10.245.7.0/24" {
		t.Errorf("ipam = %+v, want host-local over the masked pod range", conf.IPAM)
	}
	if conf.IPAM.RangeStart != "10.245.7.3" {
		t.Errorf("ipam rangeStart = %q, want 10.245.7.3: the first pod would otherwise get the host endpoint's 10.245.7.2", conf.IPAM.RangeStart)
	}
	if len(conf.IPAM.Routes) != 1 || conf.IPAM.Routes[0]["GW"] != "10.245.7.2" {
		t.Errorf("ipam routes = %v, want one through the host endpoint 10.245.7.2, under the key GW", conf.IPAM.Routes)
	}
	if !slices.Equal(conf.DNS["Nameservers"], []string{"10.96.0.10"}) || !slices.Equal(conf.DNS["Search"], []string{"svc.corp.internal"}) {
		t.Errorf("dns = %v", conf.DNS)
	}
	if len(conf.Policies) != 3 {
		t.Fatalf("%d policies, want 3", len(conf.Policies))
	}
	for _, p := range conf.Policies {
		if p.Name != "EndpointPolicy" {
			t.Errorf("policy name %q", p.Name)
		}
	}
	nat := conf.Policies[0].Value
	if nat.Type != "OutBoundNAT" || fmt.Sprint(nat.Settings["Exceptions"]) != "[10.245.0.0/16 10.96.0.0/12 192.168.1.0/24]" {
		t.Errorf("the NAT policy = %+v, want the cluster pod range, the service range and the node network excepted", nat)
	}
	for i, dst := range []string{"10.96.0.0/12", "192.168.1.31/32"} {
		v := conf.Policies[i+1].Value
		if v.Type != "SDNRoute" || v.Settings["DestinationPrefix"] != dst || v.Settings["NeedEncap"] != true {
			t.Errorf("policy %d = %+v, want an SDNRoute to %s through the host", i+1, v, dst)
		}
	}
}

func TestRenderCNIConfigRefusesWhatTheBridgeCannotBeBuiltOn(t *testing.T) {
	for name, mutate := range map[string]func(*Network){
		"an IPv6 pod range":       func(n *Network) { n.PodCIDR = netip.MustParsePrefix("fd00:245:1::/64") },
		"no pod range":            func(n *Network) { n.PodCIDR = netip.Prefix{} },
		"a pod range of four":     func(n *Network) { n.PodCIDR = netip.MustParsePrefix("10.245.1.0/30") },
		"an IPv6 node IP":         func(n *Network) { n.NodeIP = netip.MustParseAddr("fd00::31") },
		"no node network":         func(n *Network) { n.NodeNetwork = netip.Prefix{} },
		"a dual-stack pod range":  func(n *Network) { n.ClusterPodCIDR = "10.245.0.0/16,fd00:245::/56" },
		"a bad service range":     func(n *Network) { n.ServiceCIDR = "10.96.0.0" },
		"a DNS name for the DNS":  func(n *Network) { n.DNSIP = "kube-dns" },
		"an IPv6 cluster service": func(n *Network) { n.ServiceCIDR = "fd00:96::/108" },
	} {
		n := testNetwork()
		mutate(&n)
		if out, err := RenderCNIConfig(n); err == nil {
			t.Errorf("%s rendered:\n%s", name, out)
		}
	}
}

// fakeHNS is a Host Networking Service that holds networks and endpoints, and
// a host whose adapters follow them as a Windows host's do: creating a
// network moves the uplink's address to a virtual adapter, and attaching an
// endpoint gives the host an adapter at the endpoint's address.
type fakeHNS struct {
	networks  []hnsNetwork
	endpoints []hnsEndpoint
	adapters  []adapter
	requests  []string
	next      int
	fail      map[string]error
	forwarded []string
	// lag is how many more times the adapters are listed before a change to
	// them shows.
	lag     int
	pending []adapter
}

func (f *fakeHNS) id() string {
	f.next++
	return fmt.Sprintf("id-%d", f.next)
}

func (f *fakeHNS) call(method, path, request string) (json.RawMessage, error) {
	key := method + " " + path
	f.requests = append(f.requests, strings.TrimSpace(key+" "+request))
	if err := f.fail[key]; err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case key == "GET /networks":
		return json.Marshal(f.networks)
	case key == "GET /endpoints":
		return json.Marshal(f.endpoints)
	case key == "POST /networks":
		var n hnsNetwork
		if err := json.Unmarshal([]byte(request), &n); err != nil {
			return nil, err
		}
		n.ID = f.id()
		f.networks = append(f.networks, n)
		if n.NetworkAdapterName != "" {
			for i, a := range f.adapters {
				if a.Name == n.NetworkAdapterName {
					f.setAdapters(slices.Replace(slices.Clone(f.adapters), i, i+1,
						adapter{Name: a.Name}, adapter{Name: "vEthernet (" + a.Name + ")", Prefixes: a.Prefixes}))
				}
			}
		}
		return json.Marshal(n)
	case key == "POST /endpoints":
		var e hnsEndpoint
		if err := json.Unmarshal([]byte(request), &e); err != nil {
			return nil, err
		}
		e.ID = f.id()
		f.endpoints = append(f.endpoints, e)
		return json.Marshal(e)
	case method == "DELETE" && parts[0] == "networks":
		uplink := ""
		f.networks = slices.DeleteFunc(f.networks, func(n hnsNetwork) bool {
			if n.ID == parts[1] {
				uplink = n.NetworkAdapterName
				return true
			}
			return false
		})
		f.endpoints = slices.DeleteFunc(f.endpoints, func(e hnsEndpoint) bool {
			if e.VirtualNetwork == parts[1] {
				f.dropAdapter(e.IPAddress)
				return true
			}
			return false
		})
		if uplink != "" {
			f.setAdapters(f.withoutSwitch(uplink))
		}
		return nil, nil
	case method == "DELETE" && parts[0] == "endpoints":
		f.endpoints = slices.DeleteFunc(f.endpoints, func(e hnsEndpoint) bool {
			if e.ID == parts[1] {
				f.dropAdapter(e.IPAddress)
				return true
			}
			return false
		})
		return nil, nil
	case method == "POST" && len(parts) == 3 && parts[0] == "endpoints" && parts[2] == "attach":
		for _, e := range f.endpoints {
			if e.ID == parts[1] {
				ip := netip.MustParseAddr(e.IPAddress)
				f.setAdapters(append(slices.Clone(f.adapters), adapter{Name: "vEthernet (" + e.Name + ")", Prefixes: []netip.Prefix{netip.PrefixFrom(ip, 24)}}))
				return nil, nil
			}
		}
		return nil, errors.New("no such endpoint")
	}
	return nil, fmt.Errorf("unexpected HNS request %s", key)
}

func (f *fakeHNS) setAdapters(a []adapter) {
	if f.lag > 0 {
		f.pending = a
		return
	}
	f.adapters = a
}

// withoutSwitch is the adapters once the virtual switch on uplink is gone:
// its virtual adapter's addresses are back on uplink.
func (f *fakeHNS) withoutSwitch(uplink string) []adapter {
	virtual := virtualAdapterPrefix + uplink + ")"
	var back []netip.Prefix
	for _, a := range f.adapters {
		if a.Name == virtual {
			back = a.Prefixes
		}
	}
	var out []adapter
	for _, a := range f.adapters {
		switch a.Name {
		case virtual:
		case uplink:
			out = append(out, adapter{Name: uplink, Prefixes: back})
		default:
			out = append(out, a)
		}
	}
	return out
}

func (f *fakeHNS) dropAdapter(ip string) {
	f.adapters = slices.DeleteFunc(f.adapters, func(a adapter) bool {
		return len(a.Prefixes) == 1 && a.Prefixes[0].Addr().String() == ip
	})
}

func (f *fakeHNS) listAdapters() ([]adapter, error) {
	if f.pending != nil {
		if f.lag--; f.lag <= 0 {
			f.adapters, f.pending = f.pending, nil
		}
	}
	return slices.Clone(f.adapters), nil
}

func (f *fakeHNS) mutating() []string {
	return slices.DeleteFunc(slices.Clone(f.requests), func(r string) bool { return strings.HasPrefix(r, "GET ") })
}

func testNode(t *testing.T, f *fakeHNS) (node, Settings, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	n := node{
		hns:      f,
		adapters: f.listAdapters,
		forward:  func(a string) error { f.forwarded = append(f.forwarded, a); return nil },
		write:    func(path string, data []byte) error { return os.WriteFile(path, data, 0o644) },
		settle:   time.Second,
		poll:     time.Millisecond,
		out:      &out,
	}
	s := Settings{
		NodeName: "win1", NodeIP: netip.MustParseAddr("192.168.1.31"),
		ClusterPodCIDR: "10.245.0.0/16", ServiceCIDR: "10.96.0.0/12", DNSIP: "10.96.0.10", ClusterDomain: "cluster.local",
		ConfPath: filepath.Join(t.TempDir(), CNIConfFile),
	}
	return n, s, &out
}

func freshHost() *fakeHNS {
	return &fakeHNS{adapters: []adapter{
		{Name: "Loopback Pseudo-Interface 1", Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}},
		{Name: "Ethernet 2", Prefixes: []netip.Prefix{netip.MustParsePrefix("10.9.9.5/24")}},
		{Name: "Ethernet", Prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.1.31/24")}},
	}}
}

func TestSetupBuildsThePodNetworkOnAFreshHost(t *testing.T) {
	f := freshHost()
	f.lag = 3
	n, s, out := testNode(t, f)
	podCIDR := netip.MustParsePrefix("10.245.1.0/24")
	if err := n.setup(t.Context(), s, podCIDR); err != nil {
		t.Fatal(err)
	}
	wantRequests := []string{
		`POST /networks {"Name":"stratum","Type":"L2Bridge","NetworkAdapterName":"Ethernet","Subnets":[{"AddressPrefix":"10.245.1.0/24","GatewayAddress":"10.245.1.1"}]}`,
		`POST /endpoints {"Name":"cbr0","VirtualNetwork":"id-1","IPAddress":"10.245.1.2","GatewayAddress":"0.0.0.0"}`,
		`POST /endpoints/id-2/attach {"SystemType":"Host","CompartmentId":1}`,
	}
	if got := f.mutating(); !slices.Equal(got, wantRequests) {
		t.Errorf("HNS was asked\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantRequests, "\n"))
	}
	if want := []string{"vEthernet (Ethernet)", "vEthernet (cbr0)"}; !slices.Equal(f.forwarded, want) {
		t.Errorf("forwarding was turned on for %q, want %q", f.forwarded, want)
	}
	conf, err := os.ReadFile(s.ConfPath)
	if err != nil {
		t.Fatal(err)
	}
	want, err := RenderCNIConfig(testNetwork())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(conf, want) {
		t.Errorf("the CNI configuration written is not the one rendered for the node:\n%s", conf)
	}
	for _, line := range []string{"created the stratum pod network for 10.245.1.0/24", "wrote the CNI configuration"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("the output does not say %q:\n%s", line, out.String())
		}
	}

	f.requests, f.forwarded = nil, nil
	out.Reset()
	if err := n.setup(t.Context(), s, podCIDR); err != nil {
		t.Fatal(err)
	}
	if got := f.mutating(); len(got) != 0 {
		t.Errorf("a second setup changed the network under running pods: %q", got)
	}
	if out.Len() != 0 {
		t.Errorf("a second setup reported a change: %s", out.String())
	}
}

func TestSetupReplacesTheNetworkOfAnotherPodRange(t *testing.T) {
	f := freshHost()
	n, s, _ := testNode(t, f)
	if err := n.setup(t.Context(), s, netip.MustParsePrefix("10.245.1.0/24")); err != nil {
		t.Fatal(err)
	}
	f.networks = append(f.networks, hnsNetwork{ID: "nat", Name: "nat", Type: "NAT"})
	f.requests, f.forwarded = nil, nil
	f.lag = 3
	if err := n.setup(t.Context(), s, netip.MustParsePrefix("10.245.8.0/24")); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DELETE /networks/id-1",
		`POST /networks {"Name":"stratum","Type":"L2Bridge","NetworkAdapterName":"Ethernet","Subnets":[{"AddressPrefix":"10.245.8.0/24","GatewayAddress":"10.245.8.1"}]}`,
		`POST /endpoints {"Name":"cbr0","VirtualNetwork":"id-3","IPAddress":"10.245.8.2","GatewayAddress":"0.0.0.0"}`,
		`POST /endpoints/id-4/attach {"SystemType":"Host","CompartmentId":1}`,
	}
	if got := f.mutating(); !slices.Equal(got, want) {
		t.Errorf("HNS was asked\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(f.networks) != 2 || f.networks[0].Name != "nat" {
		t.Errorf("a network that is not stratum's was touched: %+v", f.networks)
	}
	if want := []string{"vEthernet (Ethernet)", "vEthernet (cbr0)"}; !slices.Equal(f.forwarded, want) {
		t.Errorf("forwarding was turned on for %q, want %q", f.forwarded, want)
	}
	conf, _ := os.ReadFile(s.ConfPath)
	if !bytes.Contains(conf, []byte(`"subnet": "10.245.8.0/24"`)) {
		t.Errorf("the CNI configuration was not rewritten for the new range:\n%s", conf)
	}
}

func TestSetupReattachesAnEndpointTheHostLost(t *testing.T) {
	f := freshHost()
	n, s, _ := testNode(t, f)
	podCIDR := netip.MustParsePrefix("10.245.1.0/24")
	if err := n.setup(t.Context(), s, podCIDR); err != nil {
		t.Fatal(err)
	}
	f.dropAdapter("10.245.1.2")
	f.requests = nil
	if err := n.setup(t.Context(), s, podCIDR); err != nil {
		t.Fatal(err)
	}
	if want := []string{`POST /endpoints/id-2/attach {"SystemType":"Host","CompartmentId":1}`}; !slices.Equal(f.mutating(), want) {
		t.Errorf("HNS was asked %q, want only the attach", f.mutating())
	}
}

func TestSetupWritesNoCNIConfigurationUntilTheNetworkStands(t *testing.T) {
	for name, key := range map[string]string{
		"the network":  "POST /networks",
		"the endpoint": "POST /endpoints",
		"the attach":   "POST /endpoints/id-2/attach",
	} {
		f := freshHost()
		f.fail = map[string]error{key: errors.New("HNS said no")}
		n, s, _ := testNode(t, f)
		n.settle = 5 * time.Millisecond
		err := n.setup(t.Context(), s, netip.MustParsePrefix("10.245.1.0/24"))
		if err == nil || !strings.Contains(err.Error(), "HNS said no") {
			t.Errorf("%s failing: setup returned %v", name, err)
		}
		if _, statErr := os.Stat(s.ConfPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s failing: a CNI configuration was written, which would mark the node Ready", name)
		}
	}
}

func TestSetupRefusesAHostWithoutTheNodeIP(t *testing.T) {
	f := freshHost()
	n, s, _ := testNode(t, f)
	s.NodeIP = netip.MustParseAddr("192.168.7.7")
	err := n.setup(t.Context(), s, netip.MustParsePrefix("10.245.1.0/24"))
	if err == nil || !strings.Contains(err.Error(), "192.168.7.7") || len(f.requests) != 0 {
		t.Errorf("setup = %v after %q, want a refusal that names the address before HNS is asked anything", err, f.requests)
	}
}

func TestDecodeResponse(t *testing.T) {
	out, err := decodeResponse("GET", "/networks", `{"Success":true,"Output":[{"ID":"a","Name":"stratum"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var nets []hnsNetwork
	if err := json.Unmarshal(out, &nets); err != nil || len(nets) != 1 || nets[0].ID != "a" || nets[0].Name != "stratum" {
		t.Errorf("decoded %+v, %v", nets, err)
	}
	if _, err := decodeResponse("POST", "/networks", `{"Success":false,"Error":"The object already exists."}`); err == nil ||
		!strings.Contains(err.Error(), "The object already exists.") || !strings.Contains(err.Error(), "POST /networks") {
		t.Errorf("a refused request decoded as %v", err)
	}
	if _, err := decodeResponse("GET", "/networks", "not json"); err == nil {
		t.Error("an answer that is not JSON decoded")
	}
}

func TestWaitPodCIDRSaysWhatItWaitsForAndReturnsTheRange(t *testing.T) {
	answers := []struct {
		cidr string
		err  error
	}{{err: errors.New(`nodes "win1" not found`)}, {}, {}, {cidr: "10.245.3.0/24"}}
	calls := 0
	get := func(context.Context) (string, error) {
		a := answers[calls]
		calls++
		return a.cidr, a.err
	}
	var out bytes.Buffer
	got, err := waitPodCIDR(t.Context(), get, "win1", time.Millisecond, &out)
	if err != nil || got != netip.MustParsePrefix("10.245.3.0/24") {
		t.Fatalf("waitPodCIDR = %v, %v", got, err)
	}
	if n := strings.Count(out.String(), "waiting for node win1"); n != 1 {
		t.Errorf("%d progress lines over a short wait, want one:\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), `nodes "win1" not found`) {
		t.Errorf("the progress line does not say why it waits:\n%s", out.String())
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitPodCIDR(ctx, func(context.Context) (string, error) { return "", nil }, "win1", time.Millisecond, &out); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled wait returned %v", err)
	}
	if _, err := waitPodCIDR(t.Context(), func(context.Context) (string, error) { return "not-a-range", nil }, "win1", time.Millisecond, &out); err == nil {
		t.Error("a pod range that does not parse was returned")
	}
}

func TestAdapterWith(t *testing.T) {
	adapters := freshHost().adapters
	a, subnet, ok := adapterWith(adapters, netip.MustParseAddr("192.168.1.31"))
	if !ok || a.Name != "Ethernet" || subnet != netip.MustParsePrefix("192.168.1.0/24") {
		t.Errorf("adapterWith = %+v, %v, %t", a, subnet, ok)
	}
	if _, _, ok := adapterWith(adapters, netip.MustParseAddr("192.168.1.32")); ok {
		t.Error("an address no adapter carries was found")
	}
}

func TestEnsureHostEndpointKeepsOneHNSNamesInAnotherCase(t *testing.T) {
	f := &fakeHNS{endpoints: []hnsEndpoint{{ID: "ep", Name: "cbr0", VirtualNetwork: "0c433c4f-d893", IPAddress: "10.245.2.2"}}}
	got, err := ensureHostEndpoint(f, hnsEndpoint{Name: "cbr0", VirtualNetwork: "0C433C4F-D893", IPAddress: "10.245.2.2"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "ep" || len(f.mutating()) != 0 {
		t.Errorf("endpoint = %q after %v; want the existing one kept and no change made", got.ID, f.mutating())
	}
}

func TestRemoveDeletesOnlyTheNetworkAndEndpointStratumMade(t *testing.T) {
	f := &fakeHNS{
		networks: []hnsNetwork{
			{ID: "net-nat", Name: "nat", Type: "NAT"},
			{ID: "net-stratum", Name: NetworkName, Type: l2Bridge},
		},
		endpoints: []hnsEndpoint{
			{ID: "ep-host", Name: hostEndpointName, VirtualNetwork: "net-stratum", IPAddress: "10.245.2.2"},
			{ID: "ep-pod", Name: "pod-a_stratum", VirtualNetwork: "net-stratum", IPAddress: "10.245.2.9"},
			{ID: "ep-other", Name: "elsewhere", VirtualNetwork: "net-nat", IPAddress: "172.20.0.5"},
		},
	}
	removed, err := remove(f)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"the host endpoint cbr0", "the pod network stratum"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
	deletes := slices.DeleteFunc(slices.Clone(f.requests), func(r string) bool { return !strings.HasPrefix(r, "DELETE") })
	if want := []string{"DELETE /endpoints/ep-host", "DELETE /networks/net-stratum"}; !slices.Equal(deletes, want) {
		t.Errorf("deleted %q, want %q: the endpoint first, then the network, and nothing of another's", deletes, want)
	}
	if len(f.networks) != 1 || f.networks[0].Name != "nat" || len(f.endpoints) != 1 || f.endpoints[0].Name != "elsewhere" {
		t.Errorf("left networks=%v endpoints=%v; want only what stratum did not make", f.networks, f.endpoints)
	}
	if again, err := remove(f); err != nil || len(again) != 0 {
		t.Errorf("a second removal = %q, %v; want nothing left to do", again, err)
	}
}

func TestRemoveReportsWhatItCouldNotDelete(t *testing.T) {
	f := &fakeHNS{
		networks: []hnsNetwork{{ID: "net-stratum", Name: NetworkName, Type: l2Bridge}},
		fail:     map[string]error{"DELETE /networks/net-stratum": errors.New("the network is in use")},
	}
	if _, err := remove(f); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("remove = %v; want the service's refusal", err)
	}
}
