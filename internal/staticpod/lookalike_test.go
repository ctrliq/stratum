package staticpod

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ownComponent lets a process the test runs, as whatever user, stand in for a
// component; TestPIDsIgnoresLookAlikes covers whose process counts.
func ownComponent(t *testing.T) {
	t.Helper()
	old := staticPodComponent
	t.Cleanup(func() { staticPodComponent = old })
	staticPodComponent = func(string, int) (bool, error) { return true, nil }
}

// TestPIDsIgnoresLookAlikes: etcd's name is anyone's to take. A pod's or an
// unprivileged user's process under it does not hold Stop up; the static pod's
// own, in a PID namespace as any pod's is, is found, or its data would be moved
// from under it.
func TestPIDsIgnoresLookAlikes(t *testing.T) {
	root := t.TempDir()
	for pid, p := range map[string]struct{ uid, nspid, cgroup string }{
		"100": {"1000", "100", "/user.slice/user-1000.slice/session-3.scope"},
		"200": {"0", "200\t1", "/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod0b7e1c3a_5d2f_4a6b_8c9d_0e1f2a3b4c5d.slice/cri-containerd-ab.scope"},
		"300": {"0", "300\t1", "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod3f2a9c0d1e4b5a6978c7d6e5f4a3b2c1.slice/cri-containerd-cd.scope"},
	} {
		dir := filepath.Join(root, pid)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"cmdline": "/usr/local/bin/etcd\x00--data-dir\x00",
			"status":  "Uid:" + strings.Repeat("\t"+p.uid, 4) + "\nNSpid:\t" + p.nspid + "\n",
			"cgroup":  "0::" + p.cgroup + "\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if pids, err := pidsIn(root, "etcd"); err != nil || !slices.Equal(pids, []int{300}) {
		t.Fatalf("pidsIn = %v, %v; want only the static pod's [300]", pids, err)
	}

	cgroup := filepath.Join(root, "300", "cgroup")
	if err := os.Remove(cgroup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cgroup, 0o755); err != nil { // EISDIR: there, and unreadable
		t.Fatal(err)
	}
	if pids, err := pidsIn(root, "etcd"); err == nil {
		t.Fatalf("pidsIn = %v with an unreadable cgroup, want an error: unknown is not gone", pids)
	}
}
