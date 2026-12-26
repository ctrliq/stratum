package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

// writeStatus writes the /proc/<pid>/status fields that say whose process it
// is: its user, and its pid in each PID namespace.
func writeStatus(t *testing.T, dir, uid, nspid string) {
	t.Helper()
	body := "Uid:" + strings.Repeat("\t"+uid, 4) + "\nNSpid:\t" + nspid + "\n"
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLegacySupervisorIgnoresLookAlikes: a pod or an unprivileged user can run
// `up` from a Stratum binary, or from one made unreadable. Neither refuses the
// start, and their binary is never opened.
func TestLegacySupervisorIgnoresLookAlikes(t *testing.T) {
	for _, tc := range []struct{ name, uid, nspid string }{
		{"a local user's", "1000", "123"},
		{"in a PID namespace", "0", "123\t1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "123")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeStatus(t, dir, tc.uid, tc.nspid)
			if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("stratum\x00up\x00"), 0o600); err != nil {
				t.Fatal(err)
			}
			pid, err := findLegacySupervisor(root, 999, func(string) (*debug.BuildInfo, error) {
				t.Error("the look-alike's binary was opened")
				return nil, errors.New("unknown image")
			})
			if pid != 0 || err != nil {
				t.Fatalf("pid=%d err=%v, want the look-alike ignored", pid, err)
			}
		})
	}
}
