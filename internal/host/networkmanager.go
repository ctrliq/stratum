package host

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"
)

const networkManagerDocs = `"NetworkManager" in the Stratum installation docs`

const nmcliNotRunning = 8

type nmRunner func(bin string, args ...string) (stdout, stderr string, code int)

// Stderr stays apart: nmcli warns there, for example on a client and daemon version mismatch.
var runNetworkManager = func(bin string, args ...string) (string, string, int) {
	var stderr bytes.Buffer
	cmd := hostCmd(bin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	o, e := strings.TrimSpace(string(out)), strings.TrimSpace(stderr.String())
	var ee *exec.ExitError
	switch {
	case err == nil:
		return o, e, 0
	case errors.As(err, &ee):
		return o, e, ee.ExitCode()
	case errors.Is(err, exec.ErrNotFound):
		return o, err.Error(), exitNotInstalled
	default:
		return o, err.Error(), exitNotRun
	}
}

var (
	procNetRoute     = "/proc/net/route"
	procNetIPv6Route = "/proc/net/ipv6_route"
)

var errNoDefaultRoute = errors.New("no default route")

// kube-vip takes the IPv4 default route, and the IPv6 one when there is none.
var defaultRouteInterface = func() (string, error) {
	b, err := os.ReadFile(procNetRoute)
	if err != nil {
		return "", err
	}
	if name, err := defaultRouteIn(string(b)); !errors.Is(err, errNoDefaultRoute) {
		return name, err
	}
	b, err = os.ReadFile(procNetIPv6Route)
	if err != nil {
		return "", err
	}
	return defaultRoute6In(string(b))
}

// defaultRoute6In reads /proc/net/ipv6_route: dest, prefix length, source, source length,
// next hop, metric, refcount, use, flags, device.
func defaultRoute6In(table string) (string, error) {
	best, bestMetric := "", uint64(0)
	for line := range strings.SplitSeq(table, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || f[0] != strings.Repeat("0", 32) || f[1] != "00" {
			continue
		}
		flags, err := strconv.ParseUint(f[8], 16, 32)
		if err != nil || flags&0x1 == 0 { // RTF_UP
			continue
		}
		metric, err := strconv.ParseUint(f[5], 16, 32)
		if err != nil {
			continue
		}
		if best == "" || metric < bestMetric {
			best, bestMetric = f[9], metric
		}
	}
	if best == "" {
		return "", errNoDefaultRoute
	}
	return best, nil
}

// defaultRouteIn returns the interface of the IPv4 default route with the lowest metric, the one
// the kernel uses and kube-vip picks.
func defaultRouteIn(table string) (string, error) {
	best, bestMetric := "", -1
	for line := range strings.SplitSeq(table, "\n") {
		// Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&0x1 == 0 { // RTF_UP
			continue
		}
		metric, err := strconv.Atoi(f[6])
		if err != nil {
			continue
		}
		if bestMetric < 0 || metric < bestMetric {
			best, bestMetric = f[0], metric
		}
	}
	if best == "" {
		return "", errNoDefaultRoute
	}
	return best, nil
}

// WarnNetworkManagerCarrier warns when the VIP interface ("" for the default) lacks ignore-carrier.
func WarnNetworkManagerCarrier(iface string) {
	run, where := runNetworkManager, defaultRouteInterface
	done := make(chan string, 1)
	go func() { done <- networkManagerCarrierLine(run, where, iface) }()
	select {
	case line := <-done:
		if line != "" {
			fmt.Println(line)
		}
	case <-time.After(nodePortCheckWait):
		fmt.Println(nmNotChecked(fmt.Sprintf("NetworkManager did not answer within %s", nodePortCheckWait)))
	}
}

func nmNotChecked(why string) string {
	return "  WARN: NetworkManager: did not check the VIP interface: " + why
}

func nmFailed(cmd, stderr string, code int) string {
	if code < 0 {
		// exitNotInstalled and exitNotRun are not process exit codes; stderr holds the error.
		return nmNotChecked(fmt.Sprintf("%s: %s", cmd, stderr))
	}
	if stderr == "" {
		return nmNotChecked(fmt.Sprintf("%s failed (exit %d)", cmd, code))
	}
	return nmNotChecked(fmt.Sprintf("%s: %s (exit %d)", cmd, stderr, code))
}

func networkManagerCarrierLine(run nmRunner, defaultIface func() (string, error), iface string) string {
	if iface == "" {
		name, err := defaultIface()
		if err != nil {
			return nmNotChecked("find the default-route interface: " + err.Error())
		}
		iface = name
	}
	out, stderr, code := run("nmcli", "-g", "GENERAL.STATE", "device", "show", iface)
	switch {
	case code == exitNotInstalled || code == nmcliNotRunning:
		return ""
	case code != 0:
		return nmFailed("nmcli device show "+iface, stderr, code)
	case out != "100 (connected)":
		// Without a connection of its own on the interface, NetworkManager removes nothing.
		return ""
	}
	cfg, stderr, code := run("NetworkManager", "--print-config")
	if code != 0 {
		return nmFailed("NetworkManager --print-config", stderr, code)
	}
	if ignoresCarrier(cfg, iface) {
		return ""
	}
	return fmt.Sprintf("  WARN: NetworkManager: %s loses its address when its link goes down and comes back while it holds the VIP; give it ignore-carrier (see %s)", iface, networkManagerDocs)
}

// --print-config lists [device*] highest priority first; plain [device] is lowest; [main] is last.
func ignoresCarrier(cfg, iface string) bool {
	var mainKeys, plain map[string]string
	var devices []map[string]string
	var cur map[string]string
	for line := range strings.SplitSeq(cfg, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			cur = map[string]string{}
			switch name := line[1 : len(line)-1]; {
			case name == "main":
				mainKeys = cur
			case name == "device":
				plain = cur
			case strings.HasPrefix(name, "device"):
				devices = append(devices, cur)
			}
		case cur != nil:
			if k, v, ok := strings.Cut(line, "="); ok {
				cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	if plain != nil {
		devices = append(devices, plain)
	}
	for _, keys := range devices {
		_, sets := keys["ignore-carrier"]
		stop, _ := keyfileBool(keys["stop-match"])
		if !sets && !stop {
			continue
		}
		if spec, ok := keys["match-device"]; ok {
			match, known := matchesDevice(spec, iface)
			if !known {
				return true
			}
			if !match {
				continue
			}
		}
		if !sets {
			// stop-match skips [main] too: an Ethernet device's default is no ignore-carrier.
			return false
		}
		on, known := keyfileBool(keys["ignore-carrier"])
		return on || !known
	}
	match, known := matchesDevice(mainKeys["ignore-carrier"], iface)
	return match || !known
}

func keyfileBool(v string) (on, known bool) {
	switch strings.ToLower(v) {
	case "yes", "true", "on", "1":
		return true, true
	case "no", "false", "off", "0":
		return false, true
	}
	return false, false
}

// shortcut: unread kinds (mac:, type:, ...) count as covering; read them if a warning is missed.
func matchesDevice(spec, iface string) (match, known bool) {
	elements := strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ';' })
	if len(elements) == 0 {
		return false, true
	}
	var positive, anyPositive, excluded bool
	for _, e := range elements {
		e = strings.TrimSpace(e)
		e, except := strings.CutPrefix(e, "except:")
		m, ok := matchesDeviceElement(e, iface)
		if !ok {
			return false, false
		}
		if except {
			excluded = excluded || m
		} else {
			anyPositive = true
			positive = positive || m
		}
	}
	return !excluded && (positive || !anyPositive), true
}

func matchesDeviceElement(e, iface string) (match, known bool) {
	if e == "*" {
		return true, true
	}
	// A backslash escapes a separator, so the split pieces are not whole names.
	if strings.HasPrefix(e, "&") || strings.HasPrefix(e, "|") || strings.Contains(e, `\`) {
		return false, false
	}
	name, ok := strings.CutPrefix(e, "interface-name:")
	if !ok {
		// Only interface-name: globs; a bare name is literal.
		if strings.Contains(e, ":") {
			return false, false
		}
		return e == iface, true
	}
	if exact, ok := strings.CutPrefix(name, "="); ok {
		return exact == iface, true
	}
	name = strings.TrimPrefix(name, "~")
	if name == "" || strings.Contains(name, "[") {
		return false, false
	}
	m, err := path.Match(name, iface)
	if err != nil {
		return false, false
	}
	return m, true
}
