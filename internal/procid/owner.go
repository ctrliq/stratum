package procid

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A process chooses its own argv and command name, and its exe path reads as
// it does in its own filesystem, so none of them says whose process it is. The
// functions below answer that from what a pod or an unprivileged user cannot
// choose: the credentials, the PID namespace and the cgroup. Each reads /proc
// again, so a caller applies its cheap argv predicate first.
//
// A process that has exited is nobody's: false, or no pod. Any other read
// failure is an error, for the reason Walk's is.

// RootOwned reports whether pid runs as root by an administrator's doing:
// every one of its user ids is 0, and its executable is not setuid. Any user
// can start a setuid program such as sudo under an argv of their choice, and
// no component or container runtime is one. An executable that cannot be
// inspected is not shown to be setuid, so it does not rule the process out.
func RootOwned(procRoot string, pid int) (bool, error) {
	st, err := readStatus(procRoot, pid)
	if Exited(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rootOwned(procRoot, pid, st), nil
}

func rootOwned(procRoot string, pid int, st status) bool {
	for _, uid := range st.uids {
		if uid != "0" {
			return false
		}
	}
	// Through the link, not its text: the link reaches the running file even
	// after it is replaced or deleted.
	fi, err := os.Stat(pidPath(procRoot, pid, "exe"))
	return err != nil || fi.Mode()&os.ModeSetuid == 0
}

// OnHost reports whether pid can be one of the processes Stratum runs directly
// on the node: root's (RootOwned), in the PID namespace procRoot shows, and not
// a pod's. A pod with hostPID shares that namespace; it is told by its pod
// cgroup together with a mount namespace other than PID 1's. Neither alone is
// enough: an administrator can start a node from a shell in either.
func OnHost(procRoot string, pid int) (bool, error) {
	st, err := readStatus(procRoot, pid)
	if Exited(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if st.pidNamespaces > 1 || !rootOwned(procRoot, pid, st) {
		return false, nil
	}
	pod, err := PodUID(procRoot, pid)
	if err != nil || pod == "" {
		return err == nil, err
	}
	own, err := os.Readlink(pidPath(procRoot, pid, "ns/mnt"))
	if err != nil {
		return true, nil // not shown to be a pod's
	}
	host, err := os.Readlink(pidPath(procRoot, 1, "ns/mnt"))
	return err != nil || own == host, nil
}

// PodUID is the UID of the pod whose cgroup pid runs in, or "" when it runs in
// none. The kubelet names the cgroup, and only root can move a process into
// another. On a node that itself runs in a pod, that outer pod is in every
// process's path, PID 1's included, and is not counted.
func PodUID(procRoot string, pid int) (string, error) {
	uids, err := podUIDs(procRoot, pid)
	if err != nil || len(uids) == 0 {
		return "", err
	}
	outer, err := podUIDs(procRoot, 1)
	if err != nil {
		return "", err
	}
	for _, uid := range uids {
		if !slices.Contains(outer, uid) {
			return uid, nil
		}
	}
	return "", nil
}

// apiPodUID is the form of a UID the API server gives a pod; a caller creating
// the pod cannot choose it. The kubelet gives a static pod a hash of its
// manifest instead, with no dashes.
var apiPodUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// IsStaticPodComponent reports whether a process already matched by
// HasArgv0Basename can be the static pod's. One in the cgroup of a pod created
// through the API is not. One in any other pod's is, whatever its UID looks
// like, and outside every pod it is if it is root's: a caller moves or deletes
// data once none is left, so only a proven look-alike is ruled out.
func IsStaticPodComponent(procRoot string, pid int) (bool, error) {
	pod, err := PodUID(procRoot, pid)
	if err != nil {
		return false, err
	}
	if pod != "" {
		return !apiPodUID.MatchString(pod), nil
	}
	return RootOwned(procRoot, pid)
}

// IsUserCgroup reports whether a cgroup path is under a non-root user's slice.
// systemd lets that user name the cgroups beneath it, so a name there that
// looks like a pod's says nothing.
func IsUserCgroup(path string) bool {
	rest, ok := strings.CutPrefix(path, "/user.slice/user-")
	return ok && !strings.HasPrefix(rest, "0.slice")
}

// podCgroup matches the kubelet's cgroup for one pod: pod<uid> under cgroupfs,
// kubepods-<qos>-pod<uid>.slice under systemd, where the UID's dashes are
// written as underscores.
var podCgroup = regexp.MustCompile(`(?:^|-)pod([0-9A-Za-z_-]+)(?:\.slice)?$`)

// podUIDs is the UID of every pod in pid's cgroup path, outermost first.
func podUIDs(procRoot string, pid int) ([]string, error) {
	b, err := os.ReadFile(pidPath(procRoot, pid, "cgroup"))
	if Exited(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the cgroup of process %d: %w", pid, err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		// "hierarchy-ID:controllers:path"; the path may hold anything.
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || IsUserCgroup(parts[2]) {
			continue
		}
		var uids []string
		kubepods := false
		for _, seg := range strings.Split(parts[2], "/") {
			kubepods = kubepods || strings.Contains(seg, "kubepods")
			if m := podCgroup.FindStringSubmatch(seg); kubepods && m != nil {
				uids = append(uids, strings.ReplaceAll(m[1], "_", "-"))
			}
		}
		if len(uids) > 0 {
			return uids, nil
		}
	}
	return nil, nil
}

// status is what identity needs from /proc/<pid>/status.
type status struct {
	uids []string // real, effective, saved and filesystem
	// pidNamespaces counts the PID namespaces the process has a pid in, from
	// the one procRoot shows inwards; 0 on a kernel without them.
	pidNamespaces int
}

func readStatus(procRoot string, pid int) (status, error) {
	path := pidPath(procRoot, pid, "status")
	b, err := os.ReadFile(path)
	if err != nil {
		return status{}, err
	}
	var st status
	// Not a Scanner: it stops at a line over its limit, and a pod sets how long
	// its Groups line, which comes before NSpid, is.
	for _, line := range strings.Split(string(b), "\n") {
		switch key, value, _ := strings.Cut(line, ":"); key {
		case "Uid":
			st.uids = strings.Fields(value)
		case "NSpid":
			st.pidNamespaces = len(strings.Fields(value))
		}
	}
	if len(st.uids) == 0 {
		return status{}, fmt.Errorf("%s has no Uid", path)
	}
	return st, nil
}

func pidPath(procRoot string, pid int, name string) string {
	return filepath.Join(procRoot, strconv.Itoa(pid), name)
}
