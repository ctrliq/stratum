package runtime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/version"
)

func TestIsGVisor(t *testing.T) {
	for path, want := range map[string]bool{
		"/usr/local/bin/runsc":              true,
		"/opt/gvisor/runsc-20261222":        true,
		"/usr/bin/runc":                     false,
		"/usr/bin/nvidia-container-runtime": false,
		"/opt/runsc/kata-runtime":           false,
	} {
		if got := isGVisor(path); got != want {
			t.Errorf("isGVisor(%s) = %v, want %v", path, got, want)
		}
	}
}

// gvisorOnDisk writes the drop-in and files for a runsc that records its PID
// and arguments, and returns the files and the record's path.
func gvisorOnDisk(t *testing.T) (gvisorFiles, string) {
	t.Helper()
	redirectRuntimeConfD(t)
	runsc := fakeBinary(t, "runsc")
	record := filepath.Join(t.TempDir(), "record")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho $$ >'"+record+"'\nprintf '%s\\n' \"$@\" >>'"+record+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := writeHandlers(io.Discard, map[string]string{"gvisor": runsc}); err != nil {
		t.Fatal(err)
	}
	return newGVisorFiles(runsc, CgroupDriver()), record
}

func TestGVisorScriptClearsOnlyTheProcessLabel(t *testing.T) {
	const spec = `{"ociVersion":"1.2.0","process":{"args":["sh","-c","echo \"selinuxLabel\":\"kept\""],"env":["A=é b"],"selinuxLabel":"%s"},"root":{"path":"rootfs"},"linux":{"mountLabel":"system_u:object_r:container_file_t:s0:c1,c2"}}`
	for name, tc := range map[string]struct{ in, want string }{
		"labelled":   {fmt.Sprintf(spec, "system_u:system_r:container_t:s0:c1,c2"), fmt.Sprintf(spec, "")},
		"unlabelled": {`{"process":{"args":["sh"]},"root":{"path":"rootfs"}}`, `{"process":{"args":["sh"]},"root":{"path":"rootfs"}}`},
		"an annotation has the name": {
			`{"process":{"cwd":"/"},"root":{"path":"rootfs"},"annotations":{"selinuxLabel":"kept"},"linux":{}}`,
			`{"process":{"cwd":"/"},"root":{"path":"rootfs"},"annotations":{"selinuxLabel":"kept"},"linux":{}}`,
		},
		"fields follow the label": {
			`{"process":{"selinuxLabel":"l","ioPriority":{"class":"c","priority":1},"execCPUAffinity":{"initial":"0"}},"root":{"path":"rootfs"},"annotations":{"selinuxLabel":"kept"}}`,
			`{"process":{"selinuxLabel":"","ioPriority":{"class":"c","priority":1},"execCPUAffinity":{"initial":"0"}},"root":{"path":"rootfs"},"annotations":{"selinuxLabel":"kept"}}`,
		},
		"spaces":         {`{"process": {"selinuxLabel": "l"}, "root": {"path": "rootfs"}}`, `{"process": {"selinuxLabel": ""}, "root": {"path": "rootfs"}}`},
		"not valid text": {"{\"process\":{\"env\":[\"\xff\"],\"selinuxLabel\":\"l\"},\"root\":{}}", "{\"process\":{\"env\":[\"\xff\"],\"selinuxLabel\":\"\"},\"root\":{}}"},
	} {
		t.Run(name, func(t *testing.T) {
			f, record := gvisorOnDisk(t)
			bundle := filepath.Join(t.TempDir(), "a bundle")
			if err := os.Mkdir(bundle, 0o700); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(bundle, "config.json")
			if err := os.WriteFile(config, []byte(tc.in), 0o644); err != nil {
				t.Fatal(err)
			}
			args := []string{"--root=/run/x", "create", "--bundle", bundle, "--pid-file", "a b", "id"}
			cmd := exec.Command(f.script, args...)
			cmd.Env = append(os.Environ(), "PATH="+brokenTools(t), "LC_ALL=en_US.UTF-8")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got, err := os.ReadFile(config); err != nil || string(got) != tc.want {
				t.Errorf("spec = %s, %v\nwant   %s", got, err, tc.want)
			}
			want := fmt.Sprintf("%d\n%s\n", cmd.Process.Pid, strings.Join(args, "\n"))
			if got, err := os.ReadFile(record); err != nil || string(got) != want {
				t.Errorf("runsc ran as %q, %v; want the started process and its arguments %q", got, err, want)
			}
		})
	}
}

// brokenTools is a PATH whose sed and mv fail, as a PATH the caller controls may.
func brokenTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"sed", "mv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestGVisorScriptWithoutABundleOnlyRunsRunsc(t *testing.T) {
	f, record := gvisorOnDisk(t)
	cmd := exec.Command(f.script, "kill", "id", "9")
	cmd.Dir = t.TempDir()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, err := os.ReadFile(record); err != nil || string(got) != fmt.Sprintf("%d\nkill\nid\n9\n", cmd.Process.Pid) {
		t.Errorf("runsc ran as %q, %v", got, err)
	}
}

func TestGVisorScriptStopsOnAnUnreadableSpec(t *testing.T) {
	f, record := gvisorOnDisk(t)
	log := filepath.Join(t.TempDir(), "log.json")
	if err := exec.Command(f.script, "--log="+log, "create", "--bundle", t.TempDir(), "id").Run(); err == nil {
		t.Error("the script succeeded without a spec")
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("runsc ran on a spec that still has its label: %v", err)
	}
	want := `{"level":"error","msg":"stratum could not clear the SELinux label in the container spec"}` + "\n"
	if got, err := os.ReadFile(log); err != nil || string(got) != want {
		t.Errorf("log = %q, %v; want %q", got, err, want)
	}
}

// gVisor's shim only kills a hung sandbox whose program it finds beside the
// script it was told to run.
func TestGVisorFilesLinkTheRealHelpers(t *testing.T) {
	redirectRuntimeConfD(t)
	runsc := fakeBinary(t, "runsc")
	if _, err := writeHandlers(io.Discard, map[string]string{"gvisor": runsc}); err != nil {
		t.Fatal(err)
	}
	f := newGVisorFiles(runsc, CgroupDriver())
	real, err := os.Stat(gvisorHelpers(runsc)[0])
	if err != nil {
		t.Fatal(err)
	}
	linked, err := os.Stat(gvisorHelpers(f.script)[0])
	if err != nil || !os.SameFile(real, linked) {
		t.Errorf("%s is not the operator's gvisor_sentry: %v", gvisorHelpers(f.script)[0], err)
	}
	want := handlersMarker + "binary_name = '" + f.script + "'\nroot = '" + filepath.Join(version.RunDir, "runsc") +
		"'\n\n[runsc_config]\n  systemd-cgroup = \"" + fmt.Sprint(CgroupDriver() == "systemd") + "\"\n"
	if got, err := os.ReadFile(f.config); err != nil || string(got) != want {
		t.Errorf("shim config = %q, %v; want %q", got, err, want)
	}
}

func TestNewGVisorFilesFollowsTheCgroupDriver(t *testing.T) {
	systemd, cgroupfs := newGVisorFiles("/opt/runsc", "systemd"), newGVisorFiles("/opt/runsc", "cgroupfs")
	if !strings.Contains(systemd.configText, "systemd-cgroup = \"true\"\n") || !strings.Contains(cgroupfs.configText, "systemd-cgroup = \"false\"\n") {
		t.Errorf("configs do not follow the cgroup driver:\n%s\n%s", systemd.configText, cgroupfs.configText)
	}
	if systemd.config == cgroupfs.config {
		t.Error("a changed setting kept its directory, so the drop-in would not change")
	}
}

func TestCheckHandlerBinaryNeedsGVisorsFiles(t *testing.T) {
	for _, name := range []string{"containerd-shim-runsc-v1", "gvisor-bin/gvisor_sentry", "gvisor-bin/gvisor-sentry-prewarmer", "gvisor-bin/gvisor-proc-umounter"} {
		runsc := fakeBinary(t, "runsc")
		file := filepath.Join(filepath.Dir(runsc), name)
		if err := CheckHandlerBinary(runsc); err != nil {
			t.Fatalf("a whole gVisor release was refused: %v", err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := CheckHandlerBinary(runsc); err == nil || !strings.Contains(err.Error(), file) {
			t.Errorf("err = %v, want one naming %s", err, file)
		}
	}
}

func TestCheckHandlersReportsADamagedGVisorFile(t *testing.T) {
	for name, damage := range map[string]func(gvisorFiles) error{
		"script missing":  func(f gvisorFiles) error { return os.Remove(f.script) },
		"script edited":   func(f gvisorFiles) error { return os.WriteFile(f.script, []byte("#!/bin/sh\n"), 0o755) },
		"script not exec": func(f gvisorFiles) error { return os.Chmod(f.script, 0o644) },
		"script a pipe": func(f gvisorFiles) error {
			return replaceWith(f.script, func(p string) error { return syscall.Mkfifo(p, 0o755) })
		},
		"config a link": func(f gvisorFiles) error {
			return replaceWith(f.config, func(p string) error {
				if err := os.WriteFile(p+".real", []byte(f.configText), 0o644); err != nil {
					return err
				}
				return os.Symlink(p+".real", p)
			})
		},
		"config missing":  func(f gvisorFiles) error { return os.Remove(f.config) },
		"helpers missing": func(f gvisorFiles) error { return os.Remove(f.helpers) },
		"helpers replaced": func(f gvisorFiles) error {
			return replaceWith(f.helpers, func(p string) error { return os.Symlink("/nonexistent", p) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			handlersHost(t, true)
			restarts := fakeSupervisor(t, false)
			h := map[string]string{"gvisor": fakeBinary(t, "runsc")}
			if _, err := ApplyHandlers(io.Discard, h, true); err != nil {
				t.Fatal(err)
			}
			f := newGVisorFiles(h["gvisor"], CgroupDriver())
			if err := damage(f); err != nil {
				t.Fatal(err)
			}
			if got := findings(CheckHandlers(h), SeverityError); !strings.Contains(got, filepath.Dir(f.script)) || !strings.Contains(got, "stratum runtime apply") {
				t.Errorf("errors = %q, want one naming the file and the repair", got)
			}
			if CheckHandlerReady(h["gvisor"]) == nil {
				t.Error("the handler counts as ready with a damaged file")
			}
			res, err := ApplyHandlers(io.Discard, h, true)
			if err != nil || res.Changed || restarts() != 1 {
				t.Errorf("repair = %+v, %v after %d restarts; want no second restart", res, err, restarts())
			}
			if got := findings(CheckHandlers(h), SeverityError); got != "" {
				t.Errorf("errors after the repair = %q", got)
			}
			if err := CheckHandlerReady(h["gvisor"]); err != nil {
				t.Errorf("not ready after the repair: %v", err)
			}
		})
	}
}

func replaceWith(path string, create func(string) error) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return create(path)
}

func TestWriteHandlersKeepsACorrectHelperLink(t *testing.T) {
	redirectRuntimeConfD(t)
	h := map[string]string{"gvisor": fakeBinary(t, "runsc")}
	if _, err := writeHandlers(io.Discard, h); err != nil {
		t.Fatal(err)
	}
	f := newGVisorFiles(h["gvisor"], CgroupDriver())
	before, err := os.Lstat(f.helpers)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.config); err != nil {
		t.Fatal(err)
	}
	if _, err := writeHandlers(io.Discard, h); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Lstat(f.helpers); err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("repairing the config replaced the link: %v", err)
	}
	if err := f.check(); err != nil {
		t.Error(err)
	}
}

// A running gVisor pod calls its script to exec, stop and delete, so the
// script must outlive a change of its handler.
func TestApplyHandlersKeepsTheOldGVisorScript(t *testing.T) {
	old := fakeBinary(t, "runsc")
	renamed := filepath.Join(filepath.Dir(old), "runsc-next")
	if err := os.WriteFile(renamed, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, next := range map[string]map[string]string{
		"moved":                         {"gvisor": fakeBinary(t, "runsc")},
		"renamed in the same directory": {"gvisor": renamed},
		"removed":                       nil,
	} {
		t.Run(name, func(t *testing.T) {
			handlersHost(t, true)
			fakeSupervisor(t, false)
			if _, err := ApplyHandlers(io.Discard, map[string]string{"gvisor": old}, true); err != nil {
				t.Fatal(err)
			}
			res, err := ApplyHandlers(io.Discard, next, false)
			if err != nil || !res.Changed || !res.Unloaded {
				t.Errorf("apply = %+v, %v; want a changed drop-in waiting for a restart", res, err)
			}
			if err := newGVisorFiles(old, CgroupDriver()).check(); err != nil {
				t.Errorf("the running pods' files changed: %v", err)
			}
		})
	}
}

func TestWriteHandlersWritesEveryGVisorHandlersFiles(t *testing.T) {
	redirectRuntimeConfD(t)
	a, b := fakeBinary(t, "runsc"), fakeBinary(t, "runsc")
	if _, err := writeHandlers(io.Discard, map[string]string{"one": a, "same": a, "two": b}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{a, b} {
		if err := newGVisorFiles(path, CgroupDriver()).check(); err != nil {
			t.Error(err)
		}
	}
}

func TestApplyHandlersRetriesAGVisorFileItCouldNotSync(t *testing.T) {
	handlersHost(t, true)
	fakeSupervisor(t, false)
	h := map[string]string{"gvisor": fakeBinary(t, "runsc")}
	failDirSync(t)
	if res, err := ApplyHandlers(io.Discard, h, true); !errors.Is(err, atomicfile.ErrNotDurable) || res.Changed {
		t.Fatalf("apply = %+v, %v; want ErrNotDurable and an unchanged drop-in", res, err)
	}
	if _, err := os.Stat(version.ContainerdRuntimeConfD); !os.IsNotExist(err) {
		t.Errorf("the drop-in was written after a file it names failed: %v", err)
	}
	syncDir = atomicfile.SyncDir
	if res, err := ApplyHandlers(io.Discard, h, true); err != nil || !res.Changed || !res.Restarted {
		t.Fatalf("retried apply = %+v, %v; want the handler loaded", res, err)
	}
	if got := findings(CheckHandlers(h), SeverityError); got != "" {
		t.Errorf("errors after the retry = %q", got)
	}
}

func TestWriteHandlersSyncsTheGVisorFilesBeforeTheDropIn(t *testing.T) {
	path := redirectRuntimeConfD(t)
	runsc := fakeBinary(t, "runsc")
	f := newGVisorFiles(runsc, CgroupDriver())
	dir := filepath.Dir(f.script)
	var synced map[string]bool
	syncDir = func(d string) error {
		if _, err := os.Stat(path); os.IsNotExist(err) && f.check() == nil {
			synced[d] = true
		}
		return nil
	}
	t.Cleanup(func() { syncDir = atomicfile.SyncDir })
	for _, state := range []string{"new", "already written"} {
		synced = map[string]bool{}
		if _, err := writeHandlers(io.Discard, map[string]string{"gvisor": runsc}); err != nil {
			t.Fatal(err)
		}
		if !synced[dir] || !synced[filepath.Dir(dir)] {
			t.Errorf("%s: synced %v before the drop-in, want %s and its parent", state, synced, dir)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	failDirSync(t)
	if _, err := writeHandlers(io.Discard, map[string]string{"gvisor": runsc}); !errors.Is(err, atomicfile.ErrNotDurable) {
		t.Errorf("err = %v, want ErrNotDurable", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the drop-in was written before its files were durable: %v", err)
	}
}

func TestWriteHandlersStopsBeforeTheDropInWhenAGVisorFileFails(t *testing.T) {
	path := redirectRuntimeConfD(t)
	runsc := fakeBinary(t, "runsc")
	dir := filepath.Dir(newGVisorFiles(runsc, CgroupDriver()).script)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := writeHandlers(io.Discard, map[string]string{"gvisor": runsc}); err == nil || !strings.Contains(err.Error(), "runtime handler gvisor") {
		t.Errorf("err = %v, want one naming the handler", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the drop-in was written without the files it names: %v", err)
	}
}
