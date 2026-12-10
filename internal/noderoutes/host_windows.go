//go:build windows

package noderoutes

import (
	"errors"
	"fmt"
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
	return recordedTable{
		owned: ownedFile{path: filepath.Join(version.RunDir, "node-routes.json")},
		host:  winRoutes{nodeIP: nodeIP},
	}
}

// winRoutes is the host's IPv4 routes. A route's interface is identified by
// its LUID, which the host keeps for an adapter across restarts.
type winRoutes struct {
	nodeIP string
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

func rowRoute(row *windows.MibIpForwardRow2) (hostRoute, bool) {
	dst, ok := addr4(&row.DestinationPrefix.Prefix)
	if !ok {
		return hostRoute{}, false
	}
	via, ok := addr4(&row.NextHop)
	if !ok {
		return hostRoute{}, false
	}
	return hostRoute{
		Route:     Route{Dst: netip.PrefixFrom(dst, int(row.DestinationPrefix.PrefixLength)), Via: via},
		Interface: row.InterfaceLuid,
	}, true
}

func (winRoutes) list() ([]hostRoute, error) {
	all, err := rows()
	if err != nil {
		return nil, err
	}
	var table []hostRoute
	for i := range all {
		if r, ok := rowRoute(&all[i]); ok {
			table = append(table, r)
		}
	}
	return table, nil
}

// nodeInterface is the LUID of the interface that carries the node IP.
func (t winRoutes) nodeInterface() (uint64, error) {
	want, err := netip.ParseAddr(t.nodeIP)
	if err != nil {
		return 0, fmt.Errorf("node IP %q: %w", t.nodeIP, err)
	}
	var table *windows.MibUnicastIpAddressTable
	if err := windows.GetUnicastIpAddressTable(windows.AF_INET, &table); err != nil {
		return 0, fmt.Errorf("GetUnicastIpAddressTable: %w", err)
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	addrs := unsafe.Slice(&table.Table[0], table.NumEntries)
	for i := range addrs {
		row := &addrs[i]
		if got, ok := addr4((*windows.RawSockaddrInet)(unsafe.Pointer(&row.Address))); ok && got == want && row.InterfaceLuid != 0 {
			return row.InterfaceLuid, nil
		}
	}
	return 0, fmt.Errorf("no interface carries the node IP %s", t.nodeIP)
}

func (winRoutes) create(r hostRoute) error {
	var row windows.MibIpForwardRow2
	procInitializeIpForwardEntry.Call(uintptr(unsafe.Pointer(&row)))
	row.InterfaceLuid = r.Interface
	row.DestinationPrefix.Prefix = sockaddr4(r.Dst.Addr())
	row.DestinationPrefix.PrefixLength = uint8(r.Dst.Bits())
	row.NextHop = sockaddr4(r.Via)
	row.Protocol = windows.MIB_IPPROTO_NETMGMT
	if code, _, _ := procCreateIpForwardEntry2.Call(uintptr(unsafe.Pointer(&row))); code != 0 {
		err := windows.Errno(code)
		if errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
			return fmt.Errorf("CreateIpForwardEntry2: %w: %w", errRouteExists, err)
		}
		return fmt.Errorf("CreateIpForwardEntry2: %w", err)
	}
	return nil
}

// remove deletes the row of the route on its interface. The row is the
// table's own, so the API is given every field it matches on.
func (winRoutes) remove(r hostRoute) error {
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
	return nil
}
