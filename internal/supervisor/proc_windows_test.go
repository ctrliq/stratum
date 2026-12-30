//go:build windows

package supervisor

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func childrenOf(t *testing.T, pid int) []string {
	t.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"(Get-CimInstance Win32_Process -Filter 'ParentProcessId="+strconv.Itoa(pid)+"').ProcessId").Output()
	if err != nil {
		t.Fatalf("list children of %d: %v", pid, err)
	}
	return strings.Fields(string(out))
}

func alive(t *testing.T, pid string) bool {
	t.Helper()
	out, _ := exec.Command("tasklist", "/FI", "PID eq "+pid, "/NH").Output()
	return strings.Contains(string(out), pid)
}

func TestTerminateGroupEndsTheChildrenToo(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 120 127.0.0.1 >NUL")
	setGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := adoptGroup(cmd); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	t.Cleanup(func() { releaseGroup(pid) })

	var children []string
	for deadline := time.Now().Add(10 * time.Second); len(children) == 0 && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		children = childrenOf(t, pid)
	}
	if len(children) == 0 {
		t.Fatal("the component started no child to check")
	}

	terminateGroup(pid)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the component outlived terminateGroup")
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if !alive(t, children[0]) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("child %s outlived terminateGroup", children[0])
}

func TestReleaseGroupEndsAStrayComponent(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 120 127.0.0.1 >NUL")
	setGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := adoptGroup(cmd); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	releaseGroup(cmd.Process.Pid)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("closing the job did not end the component")
	}
}
