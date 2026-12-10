//go:build windows

package noderoutes

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ctrliq/stratum/internal/version"
)

// HostSelector picks the nodes a Windows node routes to: every one. Nothing
// else on a Windows node knows the way to another node's pods.
const HostSelector = ""

var (
	iphlpapi                     = windows.NewLazySystemDLL("iphlpapi.dll")
	procInitializeIpForwardEntry = iphlpapi.NewProc("InitializeIpForwardEntry")
	procCreateIpForwardEntry2    = iphlpapi.NewProc("CreateIpForwardEntry2")
	procDeleteIpForwardEntry2    = iphlpapi.NewProc("DeleteIpForwardEntry2")
)

// HostTable is this host's IPv4 routing table, changed through the IP Helper
// API. Routes leave by the interface that carries nodeIP, which is looked up
// at each change: creating the pod network moves the address to a virtual
// adapter.
func HostTable(nodeIP string) Table {
	return &winTable{nodeIP: nodeIP, owned: ownedFile{path: filepath.Join(version.RunDir, "node-routes.json")}}
}

type winTable struct {
	nodeIP string
	owned  ownedFile
}

// sockaddr4 and addr4 convert between an IPv4 address and the SOCKADDR_INET
// the API carries it in.
func sockaddr4(a netip.Addr) windows.RawSockaddrInet {
	var s windows.RawSockaddrInet
	in4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(&s))
	in4.Family = windows.AF_INET
	in4.Addr = a.As4()
	return s
}

func addr4(s *windows.RawSockaddrInet) (netip.Addr, bool) {
	if s.Family != windows.AF_INET {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(s)).Addr), true
}

// rows is a copy of the host's IPv4 routes.
func rows() ([]windows.MibIpForwardRow2, error) {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_INET, &table); err != nil {
		return nil, fmt.Errorf("GetIpForwardTable2: %w", err)
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	return append([]windows.MibIpForwardRow2(nil), table.Rows()...), nil
}

func rowRoute(row *windows.MibIpForwardRow2) (Route, bool) {
	dst, ok := addr4(&row.DestinationPrefix.Prefix)
	if !ok {
		return Route{}, false
	}
	via, ok := addr4(&row.NextHop)
	if !ok {
		return Route{}, false
	}
	return Route{Dst: netip.PrefixFrom(dst, int(row.DestinationPrefix.PrefixLength)), Via: via}, true
}

func (t *winTable) Owned() ([]Route, error) {
	all, err := rows()
	if err != nil {
		return nil, err
	}
	var table []Route
	for i := range all {
		if r, ok := rowRoute(&all[i]); ok {
			table = append(table, r)
		}
	}
	return t.owned.present(table)
}

// interfaceIndex is the index of the interface that carries ip.
func interfaceIndex(ip string) (uint32, error) {
	want, err := netip.ParseAddr(ip)
	if err != nil {
		return 0, fmt.Errorf("node IP %q: %w", ip, err)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, err
	}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if got, ok := netip.AddrFromSlice(n.IP); ok && got.Unmap() == want {
					return uint32(ifc.Index), nil
				}
			}
		}
	}
	return 0, fmt.Errorf("no interface carries the node IP %s", ip)
}

// Add records the route, then creates it. A route to the same range through
// the same node that is already there is what this would create, and is kept
// as this package's.
func (t *winTable) Add(r Route) error {
	index, err := interfaceIndex(t.nodeIP)
	if err != nil {
		return err
	}
	if err := t.owned.record(r); err != nil {
		return err
	}
	var row windows.MibIpForwardRow2
	procInitializeIpForwardEntry.Call(uintptr(unsafe.Pointer(&row)))
	row.InterfaceIndex = index
	row.DestinationPrefix.Prefix = sockaddr4(r.Dst.Addr())
	row.DestinationPrefix.PrefixLength = uint8(r.Dst.Bits())
	row.NextHop = sockaddr4(r.Via)
	row.Protocol = windows.MIB_IPPROTO_NETMGMT
	if code, _, _ := procCreateIpForwardEntry2.Call(uintptr(unsafe.Pointer(&row))); code != 0 {
		if err := windows.Errno(code); !errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
			_ = t.owned.forget(r)
			return fmt.Errorf("CreateIpForwardEntry2: %w", err)
		}
	}
	return nil
}

// Delete removes every row of the route, whichever interface it left by, and
// then its record.
func (t *winTable) Delete(r Route) error {
	all, err := rows()
	if err != nil {
		return err
	}
	for i := range all {
		if got, ok := rowRoute(&all[i]); !ok || got != r {
			continue
		}
		if code, _, _ := procDeleteIpForwardEntry2.Call(uintptr(unsafe.Pointer(&all[i]))); code != 0 {
			if err := windows.Errno(code); !errors.Is(err, windows.ERROR_NOT_FOUND) {
				return fmt.Errorf("DeleteIpForwardEntry2: %w", err)
			}
		}
	}
	return t.owned.forget(r)
}
