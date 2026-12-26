package uninstall

import (
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// setProcOwner writes a process's /proc/<pid>/status: its user, and its pid in
// each PID namespace.
func setProcOwner(t *testing.T, h *datapathHost, pid, uid, nspid string) {
	t.Helper()
	body := "Uid:" + strings.Repeat("\t"+uid, 4) + "\nNSpid:\t" + nspid + "\n"
	if err := os.WriteFile(h.path("proc/"+pid+"/status"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Any process can take a kubelet's or runtime's name. One of an unprivileged
// user's, one of a setuid program such a user started and one in a pod are not
// what shares the datapath, so Cilium's is still removed.
func TestForeignRuntimesIgnoresLookAlikes(t *testing.T) {
	for _, comm := range []string{"kubelet", "cilium-agent", "containerd"} {
		t.Run(comm, func(t *testing.T) {
			fx := &hostEffects{}
			h := newDatapathHost(t, fx)
			addProc(t, h, "900", comm)
			setProcOwner(t, h, "900", "1000", "900")
			addProc(t, h, "901", comm)
			setProcOwner(t, h, "901", "0", "901\t1")
			setProcCgroup(t, h, "901", "0::/kubepods/besteffort/pod0b7e1c3a-5d2f-4a6b-8c9d-0e1f2a3b4c5d/ab")
			addProc(t, h, "902", comm)
			h.touch(t, "sudo")
			if err := os.Chmod(h.path("sudo"), 0o755|os.ModeSetuid); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(h.path("sudo"), h.path("proc/902/exe")); err != nil {
				t.Fatal(err)
			}
			foreign, bystanders, err := foreignRuntimes(fx)
			if err != nil || len(foreign)+len(bystanders) != 0 {
				t.Errorf("foreign = %q, bystanders = %q, err = %v; want the look-alikes ignored", foreign, bystanders, err)
			}
			h.touch(t, "sys/class/net/cilium_host")
			_ = teardownDatapath(io.Discard, fx)
			if !slices.ContainsFunc(h.calls, func(c string) bool { return strings.Contains(c, "cilium_host") }) {
				t.Errorf("calls = %q, want Cilium's link removed", h.calls)
			}
		})
	}
}

// A kubelet or Cilium agent in a container that is no pod's, as Docker runs
// one, has a PID namespace of its own and still shares the datapath.
func TestForeignRuntimesFindsAKubeletInAContainer(t *testing.T) {
	fx := &hostEffects{}
	h := newDatapathHost(t, fx)
	for pid, comm := range map[string]string{"900": "kubelet", "901": "cilium-agent"} {
		addProc(t, h, pid, comm)
		setProcOwner(t, h, pid, "0", pid+"\t1")
		setProcCgroup(t, h, pid, "0::/system.slice/docker-0123abcd.scope")
	}
	foreign, _, err := foreignRuntimes(fx)
	slices.Sort(foreign)
	if want := []string{"cilium-agent (pid 901)", "kubelet (pid 900)"}; err != nil || !slices.Equal(foreign, want) {
		t.Errorf("foreign = %q, err = %v; want %q", foreign, err, want)
	}
}

// CRI-O runs its conmon on the host but in the pod's cgroup. With its kubelet
// and crio stopped, that is all that shows the pods it left running, whose
// datapath must stay.
func TestForeignRuntimesFindsAMonitorInAPodsCgroup(t *testing.T) {
	for _, comm := range []string{"conmon", "containerd-shim"} {
		fx := &hostEffects{}
		h := newDatapathHost(t, fx)
		addProc(t, h, "900", comm)
		setProcCgroup(t, h, "900", "0::/kubepods/besteffort/pod0b7e1c3a-5d2f-4a6b-8c9d-0e1f2a3b4c5d/crio-conmon-ab")
		foreign, _, err := foreignRuntimes(fx)
		if err != nil || !slices.Contains(foreign, comm+" (pid 900)") {
			t.Errorf("foreign = %q, err = %v; want %s", foreign, err, comm)
		}
	}
}

// systemd lets a user name cgroups under their own slice, so a kubepods one
// there is no pod's, and Docker beside it stays a bystander.
func TestForeignRuntimesTakesNoPodEvidenceFromAUserSlice(t *testing.T) {
	fx := &hostEffects{}
	h := newDatapathHost(t, fx)
	dockerHost(t, h)
	addProc(t, h, "900", "sleep")
	setProcOwner(t, h, "900", "1000", "900")
	setProcCgroup(t, h, "900", "0::/user.slice/user-1000.slice/user@1000.service/kubepods.slice/run-1.scope")
	foreign, bystanders, err := foreignRuntimes(fx)
	if err != nil || len(foreign) != 0 || len(bystanders) == 0 {
		t.Errorf("foreign = %q, bystanders = %q, err = %v; want Docker a bystander", foreign, bystanders, err)
	}
}
