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

	"github.com/ctrliq/stratum/internal/ha"
	"github.com/ctrliq/stratum/internal/staticpod"
	"github.com/ctrliq/stratum/internal/version"
)

// rollbackPaths is the two rollbacks, each of backup set ts.
func rollbackPaths(ts string) map[string]func() error {
	return map[string]func() error{
		"stratum rollback": func() error { return RollbackNode(io.Discard, RollbackOptions{SoakSec: 1}) },
		"failed upgrade": func() error {
			bak := filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts)
			err := rollbackNode(io.Discard, errors.New("gate failed"), []backupItem{
				{name: "stratum", bak: stratumInstallPath + ".bak-" + ts, dst: stratumInstallPath},
				{name: manifestsItem, bak: bak, dst: staticpod.Dir(), dir: true},
			}, true, ts)
			if strings.Contains(err.Error(), "the node was rolled back") {
				return nil
			}
			return err
		},
	}
}

// Both rollbacks write a manifest that replaces a static pod only with kubelet
// stopped and the old containers gone: beside them, the restored etcd cannot
// bind its ports. The stratum binary goes back only after the manifests, and
// the record of the stopped kubelet lasts as long as the stop.
func TestRollbackStopsReplacedPodsBeforeRestoringThem(t *testing.T) {
	const ts = "20260928-100000"
	for path, rollback := range rollbackPaths(ts) {
		for _, tc := range []struct {
			name               string
			etcd, apiserver    string // the live manifests, "" for none
			kubeletErr, podErr error
			startErr           error // kubelet does not come back
			slowStart          bool  // kubelet's first restart fails, the next works
			wantStopped        []string
		}{
			{name: "upgraded", etcd: "new etcd", apiserver: "new api",
				wantStopped: []string{"kube-apiserver", "etcd"}},
			// Left running without its etcd, the API server would hold the restarted
			// kubelet's requests open, so it goes too, changed or not.
			{name: "only etcd is replaced", etcd: "new etcd", apiserver: "old api",
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "resumed with etcd already restored", etcd: "old etcd", apiserver: "new api",
				wantStopped: []string{"kube-apiserver"}},
			{name: "resumed with etcd left without a manifest", apiserver: "new api",
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "a pod does not stop", etcd: "new etcd", apiserver: "new api", podErr: errors.New("still running"),
				wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "kubelet does not stop", etcd: "new etcd", apiserver: "new api", kubeletErr: errors.New("still running")},
			{name: "kubelet comes back only when started again", etcd: "new etcd", apiserver: "new api",
				slowStart: true, wantStopped: []string{"kube-apiserver", "etcd"}},
			{name: "kubelet does not come back", etcd: "new etcd", apiserver: "new api",
				startErr: errors.New("start limit"), wantStopped: []string{"kube-apiserver", "etcd"}},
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
				writeTestFile(t, stratumInstallPath, "new stratum")
				writeTestFile(t, stratumInstallPath+".bak-"+ts, "old stratum")
				recorded := func() bool {
					_, err := os.Stat(stoppedKubeletRecord())
					return err == nil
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
					if got := readTestFile(t, stratumInstallPath); got != "new stratum" {
						t.Errorf("%s: stratum = %q, want the new one until the manifests are back", when, got)
					}
				}
				var steps []string
				var stopped []string
				restart := restartUnit
				swap(t, &restartUnit, func(name string) error {
					if name == "kubelet" {
						steps = append(steps, "start kubelet")
						if tc.startErr != nil {
							return tc.startErr
						}
						if tc.slowStart && !slices.Contains(steps, "stop kubelet") {
							return errors.New("start limit")
						}
					}
					return restart(name)
				})
				swap(t, &stopUnit, func(name string, _ time.Duration) error {
					steps = append(steps, "stop "+name)
					untouched("stopping kubelet")
					if !recorded() {
						t.Error("kubelet stopped with no record of it")
					}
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
				if recorded() != (tc.startErr != nil) {
					t.Errorf("record of the stopped kubelet kept = %v, want it kept only while kubelet is down", recorded())
				}
				if tc.startErr != nil {
					// The new build stays, so that running the rollback again runs this one.
					for _, want := range []string{"INCOMPLETE — stratum still", "start limit", "Do not restart stratum or reboot"} {
						if err == nil || !strings.Contains(err.Error(), want) {
							t.Errorf("err = %v, want it to say %q", err, want)
						}
					}
					if live("etcd") != "old etcd" || readTestFile(t, stratumInstallPath) != "new stratum" {
						t.Errorf("etcd %q, stratum %q, want the manifests restored and the new stratum kept",
							live("etcd"), readTestFile(t, stratumInstallPath))
					}
					return
				}
				if tc.kubeletErr != nil || tc.podErr != nil {
					if err == nil || !strings.Contains(err.Error(), "INCOMPLETE") {
						t.Errorf("err = %v, want an incomplete rollback", err)
					} else if !strings.Contains(err.Error(), "manifests, stratum") ||
						!strings.Contains(err.Error(), "Do not restart stratum or reboot") {
						t.Errorf("err = %v, want it to name what was not restored and warn against a restart", err)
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
				if got := readTestFile(t, stratumInstallPath); got != "old stratum" {
					t.Errorf("stratum = %q, want it restored", got)
				}
			})
		}
	}
}

// stratum goes back only once the restored node passes its gates: after a
// failed one, running the rollback again runs this build's rollback.
func TestRollbackKeepsStratumUntilTheGatesPass(t *testing.T) {
	const ts = "20260928-100000"
	for gate, fail := range map[string]func(t *testing.T) (mend func()){
		"rollback kube-apiserver gate": func(t *testing.T) func() {
			ready := waitStaticPodReady
			swap(t, &waitStaticPodReady, func(string, time.Duration) error { return errors.New("not listening") })
			return func() { waitStaticPodReady = ready }
		},
		// As when kubelet dies after its restart.
		"rollback health gate": func(t *testing.T) func() {
			active := unitActive
			swap(t, &unitActive, func(ctx context.Context, name string) bool { return name != "kubelet" && active(ctx, name) })
			return func() { unitActive = active }
		},
	} {
		t.Run(gate, func(t *testing.T) {
			rollbackRestartFixture(t, "")
			swap(t, &rollbackEtcdTarget, func(string) (string, error) { return "", nil })
			swap(t, &waitHealthzCtx, func(context.Context) error { return nil })
			swap(t, &stopUnit, func(string, time.Duration) error { return nil })
			swap(t, &stopStaticContainers, func(context.Context, []string) error { return nil })
			writeTestFile(t, filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts, "kube-apiserver.yaml"), "old api")
			writeTestFile(t, staticpod.Path("kube-apiserver"), "new api")
			writeTestFile(t, stratumInstallPath, "new stratum")
			writeTestFile(t, stratumInstallPath+".bak-"+ts, "old stratum")
			mend := fail(t)

			err := RollbackNode(io.Discard, RollbackOptions{SoakSec: 1})

			for _, want := range []string{gate, "`stratum` is still the new version", "run `stratum rollback` again"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to say %q", err, want)
				}
			}
			if got := readTestFile(t, stratumInstallPath); got != "new stratum" {
				t.Fatalf("stratum = %q after a failed gate, want the new one", got)
			}

			mend()
			if err := RollbackNode(io.Discard, RollbackOptions{SoakSec: 1}); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			if got := readTestFile(t, stratumInstallPath); got != "old stratum" {
				t.Errorf("stratum = %q after the rerun, want it restored", got)
			}
		})
	}
}

// A rollback killed while it had kubelet stopped leaves a set that may restore
// no host binary, which the guard refuses with a unit down. It excuses kubelet
// only where the record and the supervisor both say a rollback stopped it.
func TestRollbackRerunsPastAKubeletItStopped(t *testing.T) {
	const ts = "20260928-100000"
	for _, tc := range []struct {
		name                            string
		record, stopped, containerdDown bool
		noSet, refused                  bool
	}{
		{name: "a rollback stopped it", record: true, stopped: true},
		{name: "stopped by something else", stopped: true, refused: true},
		{name: "crashed, or stratum up still bootstrapping", record: true, refused: true},
		{name: "stratum up still bootstrapping, no record", refused: true},
		{name: "containerd down as well", record: true, stopped: true, containerdDown: true, refused: true},
		{name: "no backup set to start it for", record: true, stopped: true, noSet: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restarted := rollbackRestartFixture(t, "")
			// No host binary in the set: only stratum and the manifests.
			if err := os.Remove(filepath.Join(version.BinDir, "kubelet.bak-"+ts)); err != nil {
				t.Fatal(err)
			}
			opts := RollbackOptions{SoakSec: 1}
			if tc.noSet {
				opts.EtcdSnapshot = filepath.Join(t.TempDir(), "snapshot.db")
			} else {
				writeTestFile(t, stratumInstallPath, "new stratum")
				writeTestFile(t, stratumInstallPath+".bak-"+ts, "old stratum")
			}
			if tc.record {
				writeTestFile(t, stoppedKubeletRecord(), "")
			}
			swap(t, &unitStopped, func(string) (bool, error) { return tc.stopped, nil })
			if tc.containerdDown {
				swap(t, &unitActive, func(context.Context, string) bool { return false })
			}

			err := RollbackNode(io.Discard, opts)

			if tc.refused {
				down := "kubelet is not active"
				if tc.containerdDown {
					down = "containerd is not active"
				}
				if err == nil || !strings.Contains(err.Error(), down) || !strings.Contains(err.Error(), "nothing was changed") {
					t.Errorf("err = %v, want a refusal that %s", err, down)
				}
				if len(*restarted) != 0 {
					t.Errorf("restarted %q on a refused rollback", *restarted)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(*restarted, "kubelet") {
				t.Errorf("restarted %q, want kubelet among them", *restarted)
			}
			if got := readTestFile(t, stratumInstallPath); got != "old stratum" {
				t.Errorf("stratum = %q, want it restored", got)
			}
			if _, err := os.Stat(stoppedKubeletRecord()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the record outlived kubelet's restart: %v", err)
			}
		})
	}
}

// After a killed rollback the upgrade is refused on the stopped kubelet, which
// no amount of waiting starts: it has to say to run the rollback again.
func TestUpgradeRefusalPointsAtTheUnfinishedRollback(t *testing.T) {
	backupFixture(t)
	probeFixture(t, true, map[string]bool{"containerd": true})
	writeTestFile(t, stoppedKubeletRecord(), "")
	swap(t, &unitStopped, func(string) (bool, error) { return true, nil })

	err := UpgradeNode(io.Discard, NodeOptions{})

	for _, want := range []string{"kubelet is not active", "run `stratum rollback` again", "nothing was changed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("upgrade error missing %q: %v", want, err)
		}
	}
	if err != nil && strings.Contains(err.Error(), "bootstrapping") {
		t.Errorf("a kubelet a rollback stopped is not a node still starting: %v", err)
	}
}

// A kubelet that is down cannot act on etcd's removed manifest, so etcd, alive
// but not answering, is stopped through the container runtime.
func TestStoppingEtcdWithoutKubeletUsesTheRuntime(t *testing.T) {
	var stopped []string
	swap(t, &unitStopped, func(string) (bool, error) { return true, nil })
	refused := errors.New("containerd says no")
	swap(t, &stopStaticContainers, func(_ context.Context, names []string) error {
		stopped = names
		return refused
	})

	if err := rollbackStopEtcd(); !errors.Is(err, refused) || !slices.Equal(stopped, []string{"etcd"}) {
		t.Errorf("err = %v, stopped %q, want etcd stopped through the runtime", err, stopped)
	}

	// Not knowing is not a kubelet held stopped.
	stopped = nil
	unknown := errors.New("status request failed")
	swap(t, &unitStopped, func(string) (bool, error) { return false, unknown })
	if err := rollbackStopEtcd(); !errors.Is(err, unknown) || stopped != nil {
		t.Errorf("err = %v, stopped %q, want the lookup's error and nothing stopped", err, stopped)
	}
}

// etcdDown stands in an etcd of the restored version that is alive and does not
// answer, which a rollback stops to read its data.
func etcdDown(t *testing.T) (stops *int) {
	t.Helper()
	stops = new(int)
	swap(t, &rollbackEtcdTarget, func(string) (string, error) { return "3.6", nil })
	swap(t, &rollbackEtcdStorage, func(string) (ha.EtcdStorage, error) { return ha.EtcdStorage{}, ha.ErrEtcdNoStatus })
	swap(t, &rollbackEtcdOffline, func() (string, error) { return "3.6.0", nil })
	swap(t, &rollbackStopEtcd, func() error {
		*stops++
		return os.Remove(staticpod.Path("etcd"))
	})
	return stops
}

// Stopping an etcd that does not answer removes its manifest, unchanged or not,
// so the API server must go too, or it holds the new kubelet's requests open.
func TestRollbackStopsTheAPIServerOfAnEtcdItStopped(t *testing.T) {
	const ts = "20260928-100000"
	for path, rollback := range rollbackPaths(ts) {
		t.Run(path, func(t *testing.T) {
			rollbackRestartFixture(t, "")
			etcdDown(t)
			swap(t, &waitHealthzCtx, func(context.Context) error { return nil })
			swap(t, &stopUnit, func(string, time.Duration) error { return nil })
			var stopped []string
			swap(t, &stopStaticContainers, func(_ context.Context, names []string) error {
				stopped = names
				return nil
			})
			bak := filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts)
			for _, name := range []string{"etcd", "kube-apiserver"} {
				writeTestFile(t, filepath.Join(bak, name+".yaml"), "same")
				writeTestFile(t, staticpod.Path(name), "same")
			}
			writeTestFile(t, stratumInstallPath, "new stratum")
			writeTestFile(t, stratumInstallPath+".bak-"+ts, "old stratum")

			if err := rollback(); err != nil {
				t.Fatal(err)
			}
			if want := []string{"kube-apiserver", "etcd"}; !slices.Equal(stopped, want) {
				t.Errorf("stopped pods %q, want %q", stopped, want)
			}
			if got := readTestFile(t, staticpod.Path("etcd")); got != "same" {
				t.Errorf("etcd manifest = %q, want it put back", got)
			}
		})
	}
}

// A backed-up etcd manifest that cannot be looked at is not one that is absent.
func TestMayHoldEtcd(t *testing.T) {
	present, absent, unreadable := t.TempDir(), t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(present, "etcd.yaml"), "pod")
	// A symlink to itself: stat fails, and not with "not found".
	loop := filepath.Join(unreadable, "etcd.yaml")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{present: true, absent: false, unreadable: true} {
		if got := mayHoldEtcd(dir); got != want {
			t.Errorf("mayHoldEtcd(%s) = %v, want %v", dir, got, want)
		}
	}
}

// A lookup that fails is not an answer: both rollbacks stop before they change
// anything.
func TestRollbackRefusesWhatItCannotLookUp(t *testing.T) {
	const ts = "20260928-100000"
	for path, rollback := range rollbackPaths(ts) {
		for name, breakIt := range map[string]func(t *testing.T){
			"the processes the restore replaces": func(t *testing.T) {
				swap(t, &componentPIDs, func(string) ([]int, error) { return nil, errors.New("no /proc") })
			},
			"node state": func(t *testing.T) {
				writeTestFile(t, filepath.Join(version.K8sConfDir, "node.yaml"), "role: [")
			},
			"the manifest an earlier rollback kept": func(t *testing.T) {
				if err := os.Remove(staticpod.Path("etcd")); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(stoppedEtcdManifest(), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		} {
			t.Run(path+"/"+name, func(t *testing.T) {
				restarted := rollbackRestartFixture(t, "")
				stops := etcdDown(t)
				bak := filepath.Join(version.DataDir, "upgrade", "manifests-bak-"+ts)
				writeTestFile(t, filepath.Join(bak, "etcd.yaml"), "old etcd")
				writeTestFile(t, staticpod.Path("etcd"), "new etcd")
				writeTestFile(t, stratumInstallPath, "new stratum")
				writeTestFile(t, stratumInstallPath+".bak-"+ts, "old stratum")
				breakIt(t)

				err := rollback()

				// That case starts with no manifest.
				if got, _ := os.ReadFile(staticpod.Path("etcd")); name != "the manifest an earlier rollback kept" && string(got) != "new etcd" {
					t.Errorf("etcd manifest = %q, want it left in place", got)
				}
				if err == nil || *stops != 0 || len(*restarted) != 0 || readTestFile(t, stratumInstallPath) != "new stratum" {
					t.Errorf("err = %v, etcd stopped %d times, restarted %q, want a refusal that changes nothing",
						err, *stops, *restarted)
				}
			})
		}
	}
}
