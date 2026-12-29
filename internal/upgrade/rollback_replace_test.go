package upgrade

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/staticpod"
	"github.com/ctrliq/stratum/internal/version"
)

// Both rollbacks write a manifest that replaces a static pod only with kubelet
// stopped and the old containers gone: beside them, the restored etcd cannot
// bind its ports.
func TestRollbackStopsReplacedPodsBeforeRestoringThem(t *testing.T) {
	const ts = "20260928-100000"
	paths := map[string]func() error{
		"stratum rollback": func() error { return RollbackNode(io.Discard, RollbackOptions{SoakSec: 1}) },
		"failed upgrade": func() error {
			bak := filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts)
			err := rollbackNode(io.Discard, errors.New("gate failed"),
				[]backupItem{{name: manifestsItem, bak: bak, dst: staticpod.Dir(), dir: true}}, false, ts)
			if strings.Contains(err.Error(), "the node was rolled back") {
				return nil
			}
			return err
		},
	}
	for path, rollback := range paths {
		for _, tc := range []struct {
			name               string
			etcd, apiserver    string // the live manifests, "" for none
			kubeletErr, podErr error
			wantStopped        []string
		}{
			{name: "upgraded", etcd: "new etcd", apiserver: "new api",
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "resumed with the apiserver already restored", etcd: "new etcd", apiserver: "old api",
				wantStopped: []string{"etcd"}},
			{name: "resumed with etcd left without a manifest", apiserver: "new api",
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "a pod does not stop", etcd: "new etcd", apiserver: "new api", podErr: errors.New("still running"),
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "kubelet does not stop", etcd: "new etcd", apiserver: "new api", kubeletErr: errors.New("still running")},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				rollbackRestartFixture(t, "")
				// The etcd storage downgrade has its own tests.
				swap(t, &rollbackEtcdTarget, func(string) (string, error) { return "", nil })
				swap(t, &waitHealthzCtx, func(context.Context) error { return nil })
				bak := filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts)
				for name, m := range map[string][2]string{ // live, backed up
					"etcd":           {tc.etcd, "old etcd"},
					"kube-apiserver": {tc.apiserver, "old api"},
					"kube-scheduler": {"same", "same"},
				} {
					writeTestFile(t, filepath.Join(bak, name+".yaml"), m[1])
					if m[0] != "" {
						writeTestFile(t, staticpod.Path(name), m[0])
					}
				}
				live := func(name string) string {
					b, err := os.ReadFile(staticpod.Path(name))
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
					return string(b)
				}
				untouched := func(when string) {
					if live("etcd") != tc.etcd || live("kube-apiserver") != tc.apiserver {
						t.Errorf("%s: etcd %q, apiserver %q, want the manifests as they were", when, live("etcd"), live("kube-apiserver"))
					}
				}
				var steps []string
				var stopped []string
				restart := restartUnit
				swap(t, &restartUnit, func(name string) error {
					if name == "kubelet" {
						steps = append(steps, "start kubelet")
					}
					return restart(name)
				})
				swap(t, &stopUnit, func(name string, _ time.Duration) error {
					steps = append(steps, "stop "+name)
					untouched("stopping kubelet")
					return tc.kubeletErr
				})
				swap(t, &stopStaticContainers, func(_ context.Context, names []string) error {
					steps = append(steps, "stop pods")
					stopped = names
					untouched("stopping the pods")
					return tc.podErr
				})

				err := rollback()

				if !slices.Equal(stopped, tc.wantStopped) {
					t.Errorf("stopped pods %q, want %q", stopped, tc.wantStopped)
				}
				// Whatever happened in between, kubelet is started again.
				if i := slices.Index(steps, "stop kubelet"); i < 0 || steps[len(steps)-1] != "start kubelet" {
					t.Errorf("steps = %q, want kubelet stopped and then started", steps)
				}
				if tc.kubeletErr != nil || tc.podErr != nil {
					if err == nil || !strings.Contains(err.Error(), "INCOMPLETE") {
						t.Errorf("err = %v, want an incomplete rollback", err)
					}
					untouched("afterwards")
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if live("etcd") != "old etcd" || live("kube-apiserver") != "old api" {
					t.Errorf("etcd %q, apiserver %q, want both restored", live("etcd"), live("kube-apiserver"))
				}
			})
		}
	}
}
