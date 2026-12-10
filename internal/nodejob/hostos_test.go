package nodejob

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/ctrliq/stratum/internal/version"
)

// TestLinuxJobIsUnchanged: the Job a Linux node gets is, byte for byte, the
// one testdata/linux-job.json records from before the Job knew a node's
// operating system, whether the Spec leaves OS empty or names Linux.
func TestLinuxJobIsUnchanged(t *testing.T) {
	golden, err := os.ReadFile("testdata/linux-job.json")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.ReplaceAll(string(golden), "ghcr.io/ctrliq/stratum/busybox:unknown", version.NsenterImage)
	for _, os := range []string{"", "linux"} {
		s := testSpec()
		s.Critical = true
		s.OS = os
		got, err := json.MarshalIndent(Build(s), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if string(got)+"\n" != want {
			t.Errorf("OS %q: the Linux Job changed:\n got: %s\nwant: %s", os, got, want)
		}
	}
}

// TestWindowsJobIsAHostProcessPod: a Windows node's Job runs its argv on the
// host as a HostProcess pod under SYSTEM, from the pause image the node
// already holds, with none of what makes the Linux pod privileged, and with
// the pinning, tolerations, deadline, labels and annotations of the Linux one.
func TestWindowsJobIsAHostProcessPod(t *testing.T) {
	s := testSpec()
	s.OS = Windows
	s.Critical = true
	s.Argv = HostArgv(Windows, `C:\stage\stratum.exe`, "upgrade")
	job := Build(s)
	pod := job.Spec.Template.Spec

	sc := pod.SecurityContext
	if sc == nil || sc.WindowsOptions == nil {
		t.Fatal("the Windows pod sets no securityContext.windowsOptions")
	}
	if hp := sc.WindowsOptions.HostProcess; hp == nil || !*hp {
		t.Error("the Windows pod is not a HostProcess pod")
	}
	if u := sc.WindowsOptions.RunAsUserName; u == nil || *u != `NT AUTHORITY\SYSTEM` {
		t.Errorf("runAsUserName = %v, want NT AUTHORITY\\SYSTEM", u)
	}
	if !pod.HostNetwork {
		t.Error("a HostProcess pod must use the host's network")
	}
	if pod.HostPID {
		t.Error("the Windows pod sets hostPID")
	}
	if pod.OS == nil || pod.OS.Name != corev1.Windows {
		t.Errorf("spec.os = %v, want windows", pod.OS)
	}
	if len(pod.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	if c.SecurityContext != nil {
		t.Errorf("the Windows container carries a securityContext %+v; privileged is a Linux setting", c.SecurityContext)
	}
	if c.Image != version.WindowsSandboxImage {
		t.Errorf("image = %q, want the Windows sandbox image %q", c.Image, version.WindowsSandboxImage)
	}
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("imagePullPolicy = %q, want IfNotPresent", c.ImagePullPolicy)
	}
	if want := []string{`C:\stage\stratum.exe`, "upgrade"}; !slices.Equal(c.Command, want) {
		t.Errorf("command = %q, want %q", c.Command, want)
	}

	linux := testSpec()
	linux.Critical = true
	lj := Build(linux)
	lp := lj.Spec.Template.Spec
	if pod.NodeName != lp.NodeName || pod.NodeName != "node1" {
		t.Errorf("nodeName = %q, want node1", pod.NodeName)
	}
	if !slices.Equal(pod.Tolerations, lp.Tolerations) {
		t.Errorf("tolerations = %+v, want the Linux Job's %+v", pod.Tolerations, lp.Tolerations)
	}
	if pod.PriorityClassName != lp.PriorityClassName || pod.RestartPolicy != lp.RestartPolicy {
		t.Errorf("priority class %q and restart policy %q differ from the Linux Job's", pod.PriorityClassName, pod.RestartPolicy)
	}
	if *job.Spec.ActiveDeadlineSeconds != *lj.Spec.ActiveDeadlineSeconds || *job.Spec.BackoffLimit != *lj.Spec.BackoffLimit {
		t.Error("the Windows Job's deadline or backoff limit differs from the Linux Job's")
	}
	if job.Labels[s.LabelKey] != lj.Labels[s.LabelKey] || job.Annotations[NodeAnnotation] != "node1" {
		t.Errorf("labels %v and annotations %v differ from the Linux Job's", job.Labels, job.Annotations)
	}
}

// TestHostArgv: a Linux node's command is reached through nsenter into PID 1,
// a Windows node's is run as it is, and neither aliases the caller's slice.
func TestHostArgv(t *testing.T) {
	want := []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "-p", "--", "/usr/local/bin/stratum", "upgrade"}
	for _, os := range []string{"", "linux"} {
		if got := HostArgv(os, "/usr/local/bin/stratum", "upgrade"); !slices.Equal(got, want) {
			t.Errorf("HostArgv(%q) = %q, want %q", os, got, want)
		}
	}
	command := []string{`C:\stage\stratum.exe`, "upgrade"}
	got := HostArgv(Windows, command...)
	if !slices.Equal(got, command) {
		t.Errorf("HostArgv(windows) = %q, want the command unchanged", got)
	}
	got[0] = "changed"
	if command[0] == "changed" {
		t.Error("HostArgv(windows) returned the caller's slice")
	}
	first := HostArgv("", "a")
	_ = append(first[:len(nsenterPrefix)], "b")
	if nsenterPrefix[len(nsenterPrefix)-1] != "--" || HostArgv("", "a")[len(nsenterPrefix)] != "a" {
		t.Error("HostArgv shares its prefix between calls")
	}
}
