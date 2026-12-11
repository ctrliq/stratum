package host

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeProcSys points procSys at a directory holding the given live values.
func fakeProcSys(t *testing.T, live map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for key, v := range live {
		p := filepath.Join(dir, strings.ReplaceAll(key, ".", "/"))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := procSys
	procSys = dir
	t.Cleanup(func() { procSys = old })
}

// The EL default of 128 instances ran out on one hyperconverged node:
// the rendered file raises both inotify limits to their floors, and keeps the
// networking sysctls it always set.
func TestRenderSysctlsRaisesTheInotifyLimits(t *testing.T) {
	fakeProcSys(t, map[string]string{
		"fs.inotify.max_user_instances": "128",
		"fs.inotify.max_user_watches":   "8192",
	})
	got := renderSysctls()
	for _, want := range []string{
		"fs.inotify.max_user_instances=8192\n",
		"fs.inotify.max_user_watches=524288\n",
		"net.ipv4.ip_forward=1\n",
		"net.bridge.bridge-nf-call-iptables=1\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered sysctls lack %q:\n%s", strings.TrimSpace(want), got)
		}
	}
}

// A host tuned higher than the floor keeps its value: 99-stratum.conf sorts
// late, so writing the floor would lower it.
func TestRenderSysctlsNeverLowersATunedHost(t *testing.T) {
	fakeProcSys(t, map[string]string{
		"fs.inotify.max_user_instances": "65536",
		"fs.inotify.max_user_watches":   "1048576",
	})
	got := renderSysctls()
	for _, want := range []string{"fs.inotify.max_user_instances=65536\n", "fs.inotify.max_user_watches=1048576\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered sysctls lowered a tuned host; want %q in:\n%s", strings.TrimSpace(want), got)
		}
	}
}

// With nothing readable (no /proc/sys, a kernel without the key, garbage),
// the floor is written.
func TestRenderSysctlsWritesTheFloorWhenTheLiveValueIsUnreadable(t *testing.T) {
	fakeProcSys(t, map[string]string{"fs.inotify.max_user_watches": "not-a-number"})
	got := renderSysctls()
	for _, want := range []string{"fs.inotify.max_user_instances=8192\n", "fs.inotify.max_user_watches=524288\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q in:\n%s", strings.TrimSpace(want), got)
		}
	}
}

// fakeSysctl stands in for the sysctl binary: each call is recorded, and
// answer decides its output and error.
func fakeSysctl(t *testing.T, answer func(args []string) (string, error)) *[]string {
	t.Helper()
	var calls []string
	old := runSysctl
	runSysctl = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return answer(args)
	}
	t.Cleanup(func() { runSysctl = old })
	return &calls
}

// A start loads stratum's own files, and only those, with -p, which procps
// and BusyBox both support. It never runs --system: on procps that applies
// /etc/sysctl.conf after every drop-in, and a host that sets
// net.ipv4.conf.all.rp_filter there would take back the 0 Cilium needs.
func TestApplySysctlsLoadsOnlyStratumsOwnFiles(t *testing.T) {
	for _, c := range []struct {
		profileFile string
		want        []string
	}{
		{"", []string{"-p /etc/sysctl.d/99-stratum.conf"}},
		{"/etc/sysctl.d/99-stratum-cis.conf", []string{"-p /etc/sysctl.d/99-stratum.conf", "-p /etc/sysctl.d/99-stratum-cis.conf"}},
	} {
		calls := fakeSysctl(t, func([]string) (string, error) { return "", nil })
		if err := applySysctls(c.profileFile); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(*calls, c.want) {
			t.Errorf("profile file %q: sysctl calls = %q, want %q", c.profileFile, *calls, c.want)
		}
	}
}

// A failing key (a bridge key before br_netfilter loads) does not stop the
// next file, and the error names each file that failed, with sysctl's words.
func TestApplySysctlsAttemptsEveryFileAndNamesEachFailure(t *testing.T) {
	calls := fakeSysctl(t, func(args []string) (string, error) {
		if strings.HasSuffix(args[1], "99-stratum.conf") {
			return "sysctl: cannot stat /proc/sys/net/bridge/bridge-nf-call-iptables: No such file or directory", errors.New("exit status 1")
		}
		return "sysctl: error: 'kernel.yama.ptrace_scope' is an unknown key", errors.New("exit status 1")
	})
	err := applySysctls("/etc/sysctl.d/99-stratum-cis.conf")
	if len(*calls) != 2 {
		t.Errorf("sysctl calls = %q, want both files attempted", *calls)
	}
	for _, want := range []string{"-p /etc/sysctl.d/99-stratum.conf", "bridge-nf-call-iptables", "-p /etc/sysctl.d/99-stratum-cis.conf", "kernel.yama.ptrace_scope"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("applySysctls = %v, want %q in it", err, want)
		}
	}
}

// Under a profile with sysctls a failure stops the start; without one it is a
// warning. The profile file is the key, not which file failed.
func TestSysctlFailureIsFatalOnlyUnderAProfile(t *testing.T) {
	failed := errors.New("sysctl -p /etc/sysctl.d/99-stratum.conf: exit status 1")
	if fatal, warning := sysctlFailure("cis", "", nil); fatal != nil || warning != "" {
		t.Errorf("no failure: fatal %v, warning %q; want neither", fatal, warning)
	}
	fatal, warning := sysctlFailure("cis", "/etc/sysctl.d/99-stratum-cis.conf", failed)
	if fatal == nil || warning != "" || !strings.Contains(fatal.Error(), "under the cis profile") || !strings.Contains(fatal.Error(), "99-stratum.conf") {
		t.Errorf("under a profile: fatal %v, warning %q; want a fatal error naming the profile and the file", fatal, warning)
	}
	fatal, warning = sysctlFailure("", "", failed)
	if fatal != nil || !strings.Contains(warning, "99-stratum.conf") || !strings.Contains(warning, "pod networking can break") {
		t.Errorf("without a profile: fatal %v, warning %q; want a warning naming the file", fatal, warning)
	}
}

// The real binary's stderr reaches the error: a failing process, not a fake
// error value, which is what hid the lost diagnostics before.
func TestRunSysctlKeepsTheProcessStderr(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'sysctl: permission denied on key fs.inotify.max_user_instances' >&2\nexit 255\n"
	if err := os.WriteFile(filepath.Join(dir, "sysctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	err := applySysctls("")
	if err == nil || !strings.Contains(err.Error(), "permission denied on key fs.inotify.max_user_instances") {
		t.Errorf("applySysctls = %v, want the process's stderr in it", err)
	}
}
