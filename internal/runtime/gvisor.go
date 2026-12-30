package runtime

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/toolenv"
	"github.com/ctrliq/stratum/internal/version"
)

const (
	gvisorShimName   = "containerd-shim-runsc-v1"
	gvisorHelpersDir = "gvisor-bin"
)

// isGVisor reports whether a handler's binary is gVisor's, by its file name.
func isGVisor(path string) bool {
	return strings.HasPrefix(filepath.Base(path), "runsc")
}

// gvisorShim is gVisor's own containerd shim. runsc hangs under the runc shim,
// which waits for an output pipe the sandbox keeps open.
func gvisorShim(path string) string {
	return filepath.Join(filepath.Dir(path), gvisorShimName)
}

// gvisorHelpers are the programs a sandbox cannot start without, kept beside runsc.
func gvisorHelpers(path string) []string {
	dir := filepath.Join(filepath.Dir(path), gvisorHelpersDir)
	return []string{
		filepath.Join(dir, "gvisor_sentry"),
		filepath.Join(dir, "gvisor-sentry-prewarmer"),
		filepath.Join(dir, "gvisor-proc-umounter"),
	}
}

// gvisorScript clears the SELinux label containerd puts in every container's
// spec, which runsc refuses, then becomes runsc. The shim kills and times out
// its direct child, so the script must exec. The shim reads a failure's reason
// from the --log file. The pattern runs on to the spec's root, which follows
// the process, so it cannot match an annotation named selinuxLabel.
const gvisorScript = `#!/bin/sh
` + version.GeneratedMarker + ` (source: spec.node.runtimeHandlers)
bundle= log= prev=
for a in "$@"; do
  case $a in --log=*) log=${a#--log=} ;; esac
  if [ "$prev" = --bundle ]; then bundle=$a; fi
  prev=$a
done
if [ -n "$bundle" ]; then
  spec=$bundle/config.json
  if ! (
    PATH=` + toolenv.Path + ` LC_ALL=C
    export PATH LC_ALL
    sed 's/\("selinuxLabel": *\)"[^"]*"\(\( *, *"[^"]*": *{[^{}]*}\)* *} *, *"root": *{\)/\1""\2/' "$spec" >"$spec.nolabel" &&
      mv -f "$spec.nolabel" "$spec"
  ); then
    if [ -n "$log" ]; then
      echo '{"level":"error","msg":"stratum could not clear the SELinux label in the container spec"}' >>"$log"
    fi
    exit 1
  fi
fi
exec '%s' "$@"
`

// gvisorFiles are the files gVisor's shim needs to run one runsc.
type gvisorFiles struct {
	script, scriptText string
	config, configText string
	helpers, helpersTo string
}

// newGVisorFiles names and renders the files for the runsc at path. Their
// directory is named for their content, so a change to it reaches the drop-in
// and running pods keep the script they started with.
func newGVisorFiles(path, cgroup string) gvisorFiles {
	script := fmt.Sprintf(gvisorScript, path)
	settings := fmt.Sprintf("root = '%s'\n\n[runsc_config]\n  systemd-cgroup = \"%t\"\n",
		filepath.Join(version.RunDir, "runsc"), cgroup == "systemd")
	sum := sha256.Sum256([]byte(script + settings))
	dir := filepath.Join(filepath.Dir(version.ContainerdRuntimeConfD), fmt.Sprintf("gvisor-%x", sum[:6]))
	f := gvisorFiles{
		script: filepath.Join(dir, "runsc"), scriptText: script,
		config: filepath.Join(dir, "shim.toml"),
		// The shim kills a hung sandbox only if its program is found beside the script.
		helpers: filepath.Join(dir, gvisorHelpersDir), helpersTo: filepath.Join(filepath.Dir(path), gvisorHelpersDir),
	}
	f.configText = handlersMarker + fmt.Sprintf("binary_name = '%s'\n", f.script) + settings
	return f
}

// check reports the first file that is missing or not as rendered.
func (f gvisorFiles) check() error {
	if err := checkContent(f.script, f.scriptText, 0o755); err != nil {
		return err
	}
	if err := checkContent(f.config, f.configText, 0o644); err != nil {
		return err
	}
	if !f.linked() {
		return fmt.Errorf("%s is not a link to %s", f.helpers, f.helpersTo)
	}
	return nil
}

func (f gvisorFiles) linked() bool {
	to, err := os.Readlink(f.helpers)
	return err == nil && to == f.helpersTo
}

func checkContent(path, want string, perm fs.FileMode) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode() == perm {
		got, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(got) == want {
			return nil
		}
	}
	return fmt.Errorf("%s is not as stratum writes it", path)
}

// write syncs the directories even when the files are already there: an
// earlier write may have failed before its sync.
func (f gvisorFiles) write() error {
	if f.check() != nil {
		if err := f.replace(); err != nil {
			return err
		}
	}
	dir := filepath.Dir(f.script)
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if err := syncDir(d); err != nil {
			return fmt.Errorf("%w: %w", atomicfile.ErrNotDurable, err)
		}
	}
	return nil
}

func (f gvisorFiles) replace() error {
	if err := os.MkdirAll(filepath.Dir(f.script), 0o755); err != nil {
		return err
	}
	if err := atomicfile.WriteFileWith(f.script, []byte(f.scriptText), 0o755, atomicfileSeams()); err != nil {
		return err
	}
	if err := atomicfile.WriteFileWith(f.config, []byte(f.configText), 0o644, atomicfileSeams()); err != nil {
		return err
	}
	// A running shim looks through the link to kill a hung sandbox.
	if f.linked() {
		return nil
	}
	if err := os.Remove(f.helpers); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Symlink(f.helpersTo, f.helpers)
}

// eachGVisor calls fn with the files of every gVisor handler, in name order.
func eachGVisor(handlers map[string]string, cgroup string, fn func(gvisorFiles) error) error {
	for _, name := range slices.Sorted(maps.Keys(handlers)) {
		if !isGVisor(handlers[name]) {
			continue
		}
		if err := fn(newGVisorFiles(handlers[name], cgroup)); err != nil {
			return fmt.Errorf("runtime handler %s: %w", name, err)
		}
	}
	return nil
}
