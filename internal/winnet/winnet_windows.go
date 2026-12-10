//go:build windows

package winnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/version"
)

var (
	vmcompute   = windows.NewLazySystemDLL("vmcompute.dll")
	procHNSCall = vmcompute.NewProc("HNSCall")
)

// service is the host's Host Networking Service, called through the API the
// Containers feature installs. It takes and answers the JSON documents of the
// service's first schema, which has the request that attaches an endpoint to
// the host.
type service struct{}

func (service) call(method, path, request string) (json.RawMessage, error) {
	if err := procHNSCall.Find(); err != nil {
		return nil, fmt.Errorf("the Host Networking Service is not on this host: %w", err)
	}
	args := make([]*uint16, 3)
	for i, s := range []string{method, path, request} {
		p, err := windows.UTF16PtrFromString(s)
		if err != nil {
			return nil, fmt.Errorf("HNS %s %s: %w", method, path, err)
		}
		args[i] = p
	}
	var response *uint16
	hr, _, _ := syscall.SyscallN(procHNSCall.Addr(), uintptr(unsafe.Pointer(args[0])), uintptr(unsafe.Pointer(args[1])),
		uintptr(unsafe.Pointer(args[2])), uintptr(unsafe.Pointer(&response)))
	if int32(hr) < 0 {
		// A Win32 error travels in an HRESULT's low word.
		if hr&0x1fff0000 == 0x00070000 {
			hr &= 0xffff
		}
		return nil, fmt.Errorf("HNS %s %s: %w", method, path, syscall.Errno(hr))
	}
	if response == nil {
		return nil, fmt.Errorf("HNS %s %s: no answer", method, path)
	}
	text := windows.UTF16PtrToString(response)
	windows.CoTaskMemFree(unsafe.Pointer(response))
	return decodeResponse(method, path, text)
}

// enableForwarding turns IPv4 forwarding on for an adapter with netsh, run
// from the system directory and not from PATH.
func enableForwarding(adapter string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	out, err := exec.Command(filepath.Join(dir, "netsh.exe"), "interface", "ipv4", "set", "interface", adapter, "forwarding=enabled").CombinedOutput()
	if err != nil {
		return fmt.Errorf("netsh: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var (
	ready     = make(chan struct{})
	readyOnce sync.Once
)

// Run builds the node's pod network once the cluster has given the node its
// pod range, and returns when it stands. Until then the kubelet reports the
// node NotReady, as it has no CNI configuration.
func Run(ctx context.Context, s Settings, out io.Writer) error {
	kubeconfig := filepath.Join(version.KubeconfigDir, "kubelet.kubeconfig")
	podCIDR, err := waitPodCIDR(ctx, nodePodCIDR(kubeconfig, s.NodeName), s.NodeName, 3*time.Second, out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.ConfPath), 0o755); err != nil {
		return err
	}
	n := node{
		hns:      service{},
		adapters: systemAdapters,
		forward:  enableForwarding,
		write:    func(path string, data []byte) error { return atomicfile.WriteFile(path, data, 0o644) },
		settle:   2 * time.Minute,
		poll:     time.Second,
		out:      out,
	}
	if err := n.setup(ctx, s, podCIDR); err != nil {
		return err
	}
	readyOnce.Do(func() { close(ready) })
	return nil
}

// WaitReady waits until Run has built the pod network. kube-proxy starts
// after it: its proxier looks the network up by name and exits without it.
func WaitReady(ctx context.Context) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return errors.Join(errors.New("the pod network is not built yet"), ctx.Err())
	}
}

// Remove deletes the node's pod network and the host's endpoint on it from
// the Host Networking Service, for a node that is being uninstalled, and
// returns what it deleted. Every container on the network must have been
// stopped. A host without the service has neither.
func Remove() ([]string, error) {
	if err := procHNSCall.Find(); err != nil {
		return nil, nil
	}
	return remove(service{})
}
