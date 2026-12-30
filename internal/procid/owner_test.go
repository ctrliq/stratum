package procid

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const (
	apiUID    = "0b7e1c3a-5d2f-4a6b-8c9d-0e1f2a3b4c5d"
	outerUID  = "ffffffff-5d2f-4a6b-8c9d-0e1f2a3b4c5d"
	staticUID = "3f2a9c0d1e4b5a6978c7d6e5f4a3b2c1"

	apiSystemd     = "/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod0b7e1c3a_5d2f_4a6b_8c9d_0e1f2a3b4c5d.slice/cri-containerd-ab.scope"
	apiCgroupfs    = "/kubepods/besteffort/pod" + apiUID + "/ab"
	staticSystemd  = "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + staticUID + ".slice/cri-containerd-ab.scope"
	staticCgroupfs = "/kubepods/burstable/pod" + staticUID + "/ab"
	outerPod       = "/kubepods/burstable/pod" + outerUID + "/node"
	service        = "/system.slice/stratum.service"
	session        = "/user.slice/user-1000.slice/session-3.scope"

	hostMnt, podMnt = "mnt:[1]", "mnt:[2]"
)

// owned is one process as /proc shows whose it is.
type owned struct {
	uids, nspid string
	cgroup      string // the path, or whole lines when it holds a ':'
	mnt         string
	setuid      bool
}

// writeOwned writes p's /proc entry for pid.
func writeOwned(t *testing.T, root string, pid int, p owned) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "ns"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Groups comes between Uid and NSpid, and its length is the process's choice.
	status := "Name:\tkubelet\nUid:\t" + strings.ReplaceAll(p.uids, " ", "\t") +
		"\nGroups:\t" + strings.Repeat("1000000 ", 20000) + "\n"
	if p.nspid != "" {
		status += "NSpid:\t" + strings.ReplaceAll(p.nspid, " ", "\t") + "\n"
	}
	cgroup := p.cgroup
	if !strings.Contains(cgroup, ":") {
		cgroup = "0::" + cgroup
	}
	exe := filepath.Join(t.TempDir(), "exe")
	for path, body := range map[string]string{filepath.Join(dir, "status"): status, filepath.Join(dir, "cgroup"): cgroup + "\n", exe: ""} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if p.setuid {
		if err := os.Chmod(exe, 0o755|os.ModeSetuid); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p.mnt, filepath.Join(dir, "ns", "mnt")); err != nil {
		t.Fatal(err)
	}
}

// TestLookAlikesAreRuledOut: which processes can be one Stratum runs on the
// node, and which can be a static pod's, by what a process cannot choose.
func TestLookAlikesAreRuledOut(t *testing.T) {
	const root0, user = "0 0 0 0", "1000 1000 1000 1000"
	for _, tc := range []struct {
		name      string
		p         owned
		init      string // PID 1's cgroup, /init.scope when empty
		onHost    bool
		staticPod bool
	}{
		{"the node's own process", owned{root0, "100", service, hostMnt, false}, "", true, true},
		{"on a kernel that reports no PID namespaces", owned{root0, "", service, hostMnt, false}, "", true, true},
		{"started from a login session through sudo", owned{root0, "100", session, hostMnt, false}, "", true, true},
		{"from a service with a mount namespace of its own", owned{root0, "100", service, podMnt, false}, "", true, true},
		{"a local user's", owned{user, "100", session, hostMnt, false}, "", false, false},
		{"a user's, root in a user and PID namespace", owned{user, "100 1", session, podMnt, false}, "", false, false},
		{"a setuid program a user started", owned{"1000 0 0 0", "100", session, hostMnt, true}, "", false, false},
		{"a setuid program that made itself root throughout", owned{root0, "100", session, hostMnt, true}, "", false, false},
		{"a user's, in a cgroup named like a static pod's", owned{user, "100", "/user.slice/user-1000.slice/user@1000.service/kubepods-pod" + staticUID + ".slice", hostMnt, false}, "", false, false},
		{"a pod's, systemd driver", owned{root0, "100 1", apiSystemd, podMnt, false}, "", false, false},
		{"a pod's, cgroupfs driver", owned{root0, "100 1", apiCgroupfs, podMnt, false}, "", false, false},
		{"a pod's, cgroup v1", owned{root0, "100 1", "12:pids:/\n4:memory:" + apiCgroupfs, podMnt, false}, "", false, false},
		{"a hostPID pod's", owned{root0, "100", apiSystemd, podMnt, false}, "", false, false},
		{"the host's, put in a pod's cgroup by its runtime", owned{root0, "100", apiSystemd, hostMnt, false}, "", true, false},
		{"a static pod's, systemd driver", owned{root0, "100 1", staticSystemd, podMnt, false}, "", false, true},
		{"a static pod's, cgroupfs driver", owned{root0, "100 1", staticCgroupfs, podMnt, false}, "", false, true},
		{"a static pod's, not run as root", owned{"65532 65532 65532 65532", "100 1", staticSystemd, podMnt, false}, "", false, true},
		{"root's in a container that is not a pod's", owned{root0, "100 1", "/system.slice/docker-ab.scope", podMnt, false}, "", false, true},
		{"the node's own, on a node in a pod", owned{root0, "100", outerPod, hostMnt, false}, outerPod, true, true},
		{"a static pod's, on a node in a pod", owned{root0, "100 1", outerPod + staticCgroupfs, podMnt, false}, outerPod, false, true},
		{"a pod's, on a node in a pod", owned{root0, "100 1", outerPod + apiCgroupfs, podMnt, false}, outerPod, false, false},
		{"a static pod's of another cluster, in a pod", owned{root0, "100 1 1", apiCgroupfs + staticCgroupfs, podMnt, false}, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			init := tc.init
			if init == "" {
				init = "/init.scope"
			}
			writeOwned(t, root, 1, owned{root0, "1", init, hostMnt, false})
			writeOwned(t, root, 100, tc.p)
			if got, err := OnHost(root, 100); err != nil || got != tc.onHost {
				t.Errorf("OnHost = %v, %v; want %v", got, err, tc.onHost)
			}
			if got, err := IsStaticPodComponent(root, 100); err != nil || got != tc.staticPod {
				t.Errorf("IsStaticPodComponent = %v, %v; want %v", got, err, tc.staticPod)
			}
		})
	}
}

// TestOwnerOfAnExitedOrUnreadableProcess: an exited process is nobody's; one
// whose files cannot be read is unknown, which is an error, never a no.
func TestOwnerOfAnExitedOrUnreadableProcess(t *testing.T) {
	checks := map[string]func(string, int) (bool, error){"RootOwned": RootOwned, "OnHost": OnHost, "IsStaticPodComponent": IsStaticPodComponent}
	for name, check := range checks {
		if got, err := check(t.TempDir(), 100); err != nil || got {
			t.Errorf("%s of an exited process = %v, %v; want false", name, got, err)
		}
	}
	for _, tc := range []struct {
		name, file string
		spoil      func(path string) error
	}{
		{"a status with no Uid", "status", func(p string) error { return os.WriteFile(p, []byte("Name:\tx\n"), 0o600) }},
		{"an unreadable status", "status", func(p string) error { return syscall.Mkdir(p, 0o700) }}, // EISDIR
		{"an unreadable cgroup", "cgroup", func(p string) error { return syscall.Mkdir(p, 0o700) }},
	} {
		root := t.TempDir()
		writeOwned(t, root, 100, owned{"0 0 0 0", "100", service, hostMnt, false})
		path := filepath.Join(root, "100", tc.file)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := tc.spoil(path); err != nil {
			t.Fatal(err)
		}
		for name, check := range checks {
			if name == "RootOwned" && tc.file == "cgroup" {
				continue // does not read it
			}
			if got, err := check(root, 100); err == nil || got {
				t.Errorf("%s with %s = %v, %v; want an error", name, tc.name, got, err)
			}
		}
	}
}
