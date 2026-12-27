package uninstall

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/registry"
)

// containerd's certs.d and the CNI configuration directory are the host's, and
// can hold files of the host's own containerd or Docker. Uninstall removes only
// the files Stratum's node wrote there, then each directory if nothing is left.

const (
	registryPreviewDetail = "the registry entries stratum generated from registries.yaml; entries written by hand stay, and the directory goes only when it is empty"
	cniPreviewDetail      = "Cilium's " + host.CiliumCNIConf + "; other files stay, and the directory goes only when it is empty. All of it stays while another kubelet or container runtime is running"
)

// maxNamedLeftovers bounds how many of a kept directory's entries are named.
const maxNamedLeftovers = 5

// removeSharedConfig removes Stratum's own files from the two directories. A
// run whose layout names neither does nothing.
func removeSharedConfig(w io.Writer, fx *hostEffects) error {
	var errs []error
	if fx.certsDir != "" {
		if err := registry.RemoveGenerated(fx.certsDir); err != nil {
			errs = append(errs, err)
		}
		errs = append(errs, removeSharedDirIfEmpty(w, fx, fx.certsDir))
	}
	if fx.cniDir != "" {
		if err := noOtherRuntime(fx, fx.cniDir); err != nil {
			fmt.Fprintf(w, "  %v\n", err)
			errs = append(errs, err)
		} else {
			if err := os.Remove(filepath.Join(fx.cniDir, host.CiliumCNIConf)); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			errs = append(errs, removeSharedDirIfEmpty(w, fx, fx.cniDir))
		}
	}
	return errors.Join(errs...)
}

// removeSharedDirIfEmpty removes dir with rmdir, which refuses a directory that
// holds anything, a mount point and a symlink. Each of those stays and is
// reported.
func removeSharedDirIfEmpty(w io.Writer, fx *hostEffects, dir string) error {
	if fx.removeEmptyDir == nil {
		return unsetEffect("removeEmptyDir")
	}
	err := fx.removeEmptyDir(dir)
	why := ""
	switch {
	case err == nil || errors.Is(err, os.ErrNotExist):
		return nil
	case errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST):
		why = "stratum did not write what it holds" + namedEntries(dir)
	case errors.Is(err, syscall.EBUSY):
		why = "it is a mount point"
	case errors.Is(err, syscall.ENOTDIR):
		why = "it is not a plain directory"
	default:
		return &os.PathError{Op: "rmdir", Path: dir, Err: err}
	}
	fmt.Fprintf(w, "  left %s in place: %s\n", dir, why)
	return nil
}

func namedEntries(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	var names []string
	for i, e := range entries {
		if i == maxNamedLeftovers {
			names = append(names, fmt.Sprintf("and %d more", len(entries)-i))
			break
		}
		names = append(names, e.Name())
	}
	return " (" + strings.Join(names, ", ") + ")"
}
