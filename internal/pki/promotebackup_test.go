package pki

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/ctrliq/stratum/internal/atomicfile"
	"github.com/ctrliq/stratum/internal/version"
)

// The promotion renames over the live file, so a live file that cannot be read
// or backed up must stop it with the pair whole. A missing one must not.
func TestPromoteKeepsTheLivePairWithoutABackup(t *testing.T) {
	for _, p := range []struct {
		name    string
		exts    []string
		promote func() error
	}{
		{"ca", []string{"crt", "key"}, func() error { return promotePair("ca") }},
		{"sa", []string{"key", "pub"}, PromoteSA},
	} {
		setup := func(t *testing.T) {
			orig := version.PKIDir
			version.PKIDir = t.TempDir()
			t.Cleanup(func() { version.PKIDir = orig })
			for _, ext := range p.exts {
				for _, f := range []string{path(p.name, ext), path(p.name+"-new", ext)} {
					if err := os.WriteFile(f, []byte(f), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		untouched := func(t *testing.T, exts []string) {
			for _, ext := range exts {
				if got := string(readFile(t, path(p.name, ext))); got != path(p.name, ext) {
					t.Errorf("live %s.%s was replaced", p.name, ext)
				}
				readFile(t, path(p.name+"-new", ext))
			}
		}
		// The second file, so a promotion that renames as it goes is caught.
		t.Run(p.name+" read error", func(t *testing.T) {
			setup(t)
			bad := path(p.name, p.exts[1])
			if err := os.Remove(bad); err != nil {
				t.Fatal(err)
			}
			// A symlink loop fails to read for any user, and a rename would replace it.
			if err := os.Symlink(bad, bad); err != nil {
				t.Fatal(err)
			}
			if err := p.promote(); !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("promote = %v, want the read error", err)
			}
			untouched(t, p.exts[:1])
			readFile(t, path(p.name+"-new", p.exts[1]))
		})
		t.Run(p.name+" backup write error", func(t *testing.T) {
			setup(t)
			writeSeams = atomicfile.Seams{SyncFile: func(*os.File) error { return syscall.EIO }}
			t.Cleanup(func() { writeSeams = atomicfile.Seams{} })
			if err := p.promote(); !errors.Is(err, syscall.EIO) {
				t.Fatalf("promote = %v, want the write error", err)
			}
			untouched(t, p.exts)
		})
		t.Run(p.name+" no live pair", func(t *testing.T) {
			setup(t)
			for _, ext := range p.exts {
				if err := os.Remove(path(p.name, ext)); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.promote(); err != nil {
				t.Fatal(err)
			}
			for _, ext := range p.exts {
				readFile(t, path(p.name, ext))
				if _, err := os.Stat(path(p.name+".pre-carotate", ext)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("backup of a missing %s.%s: %v", p.name, ext, err)
				}
			}
		})
	}
}
