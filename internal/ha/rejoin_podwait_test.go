package ha

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

var errStopReached = errors.New("stop reached")

type podWaitFake struct {
	now      time.Time
	slept    time.Duration
	exists   map[string]bool
	running  func(name string) bool
	etcdSeen bool
	stops    []string
	seenAt   []bool
}

// newPodWaitFake drives the real wipe step with every host effect replaced.
// The stop returns errStopReached, so the step returns before it checks the
// listener or touches the etcd data dir.
func newPodWaitFake(t *testing.T) *podWaitFake {
	t.Helper()
	f := &podWaitFake{now: time.Unix(1_700_000_000, 0), exists: map[string]bool{"kube-apiserver": true, "etcd": true}}
	oldExists, oldRunning, oldStop := rejoinPodExists, rejoinPodRunning, rejoinStopPod
	oldNow, oldSleep := rejoinNow, rejoinSleep
	oldWait, oldPoll := rejoinPodStartWait, rejoinPollInterval
	t.Cleanup(func() {
		rejoinPodExists, rejoinPodRunning, rejoinStopPod = oldExists, oldRunning, oldStop
		rejoinNow, rejoinSleep = oldNow, oldSleep
		rejoinPodStartWait, rejoinPollInterval = oldWait, oldPoll
	})
	rejoinPodStartWait, rejoinPollInterval = 2*time.Minute, 2*time.Second
	rejoinNow = func() time.Time { return f.now }
	rejoinSleep = func(d time.Duration) { f.now = f.now.Add(d); f.slept += d }
	rejoinPodExists = func(name string) bool { return f.exists[name] }
	rejoinPodRunning = func(name string) bool {
		r := f.running(name)
		if name == "etcd" && r {
			f.etcdSeen = true
		}
		return r
	}
	rejoinStopPod = func(name string) error {
		f.stops = append(f.stops, name)
		f.seenAt = append(f.seenAt, f.etcdSeen)
		return errStopReached
	}
	return f
}

func (f *podWaitFake) wipe(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if err := rejoinWipeLocalState(&out); !errors.Is(err, errStopReached) {
		t.Fatalf("wipe returned %v, want the stop's error", err)
	}
	if len(f.stops) == 0 {
		t.Fatal("the wipe never stopped a static pod")
	}
	return out.String()
}

func TestRejoinWaitsForEtcdToStartBeforeStoppingIt(t *testing.T) {
	f := newPodWaitFake(t)
	polls := 0
	f.running = func(name string) bool {
		if name != "etcd" {
			return true
		}
		polls++
		return polls >= 3
	}
	out := f.wipe(t)
	if !f.seenAt[0] {
		t.Errorf("rejoin stopped %s before etcd had started; output:\n%s", f.stops[0], out)
	}
	if n := strings.Count(out, "waiting for etcd to start before stopping it"); n != 1 {
		t.Errorf("rejoin printed the etcd wait line %d times, want once; output:\n%s", n, out)
	}
}

func TestRejoinStopsAnywayWhenTheStaticPodsNeverStart(t *testing.T) {
	f := newPodWaitFake(t)
	f.running = func(string) bool { return false }
	out := f.wipe(t)
	if !strings.Contains(out, "kube-apiserver did not start within 2m0s; stopping it anyway") {
		t.Errorf("rejoin gave no time-out line; output:\n%s", out)
	}
	if strings.Contains(out, "waiting for etcd") {
		t.Errorf("rejoin waited for etcd after the shared wait ran out; output:\n%s", out)
	}
	if f.slept > rejoinPodStartWait+rejoinPollInterval {
		t.Errorf("rejoin waited %v, want at most %v in all", f.slept, rejoinPodStartWait+rejoinPollInterval)
	}
}

func TestRejoinDoesNotWaitForRunningStaticPods(t *testing.T) {
	f := newPodWaitFake(t)
	f.running = func(string) bool { return true }
	out := f.wipe(t)
	if f.slept != 0 || strings.Contains(out, "waiting for") {
		t.Errorf("rejoin waited %v for static pods that already run; output:\n%s", f.slept, out)
	}
}

func TestRejoinDoesNotWaitForStaticPodsWithoutAManifest(t *testing.T) {
	f := newPodWaitFake(t)
	f.exists = map[string]bool{}
	f.running = func(string) bool { return false }
	out := f.wipe(t)
	if f.slept != 0 || strings.Contains(out, "waiting for") {
		t.Errorf("rejoin waited %v for static pods with no manifest; output:\n%s", f.slept, out)
	}
}
