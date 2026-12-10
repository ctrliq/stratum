//go:build windows

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrExitToRestart is what a re-exec ends the supervisor with on Windows,
// where a process cannot be replaced in place: the node exits with it, and
// the Service Control Manager, which restarts a service that failed, starts
// the installed binary.
var ErrExitToRestart = errors.New("a Windows process cannot be replaced in place; this one ends so that the Service Control Manager starts the installed binary")

var execProcess = func(string, []string, []string) error { return ErrExitToRestart }

// canExecute reports whether the regular file fi may be executed: any may,
// as Windows keeps no execute permission in a file's mode.
func canExecute(os.FileInfo) bool { return true }

// group is a running component's Job Object and a handle to its first
// process. The process handle keeps the pid from being reused while the
// entry exists.
type group struct {
	job, proc windows.Handle
}

// jobs holds each running component's group, keyed by the pid of its first
// process. jobsMu is held across every use of a handle, so one cannot be
// closed, and its value reused, under a call that is still using it.
var (
	jobsMu sync.Mutex
	jobs   = map[int]group{}
)

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// setGroup starts cmd suspended, so adoptGroup can place it in its job
// before it runs and no child it starts is left outside the job.
func setGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED,
	}
}

// adoptGroup places the suspended cmd in a new Job Object, which its
// children join, so a stop ends them too, and then lets it run. Closing the
// job's last handle ends them as well, so they do not outlive the
// supervisor.
func adoptGroup(cmd *exec.Cmd) error {
	pid := cmd.Process.Pid
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create a job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("configure the job object: %w", err)
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(proc)
		_ = windows.CloseHandle(job)
		return fmt.Errorf("assign process %d to its job object: %w", pid, err)
	}
	if status, _, _ := ntResumeProcess.Call(uintptr(proc)); status != 0 {
		_ = windows.CloseHandle(proc)
		_ = windows.CloseHandle(job)
		return fmt.Errorf("resume process %d: %w", pid, windows.NTStatus(status))
	}
	jobsMu.Lock()
	jobs[pid] = group{job: job, proc: proc}
	jobsMu.Unlock()
	return nil
}

func releaseGroup(pid int) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	g, ok := jobs[pid]
	if !ok {
		return
	}
	delete(jobs, pid)
	_ = windows.CloseHandle(g.job)
	_ = windows.CloseHandle(g.proc)
}

// terminateGroup ends every process in the component's job. Windows has no
// signal a console-less process can be asked to stop with, so the graceful
// and the forced stop are the same call.
func terminateGroup(pid int) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if g, ok := jobs[pid]; ok {
		_ = windows.TerminateJobObject(g.job, 1)
	}
}

// killGroup does nothing: terminateGroup has already forced the stop, and by
// the time an escalation runs the pid may belong to the component's
// replacement.
func killGroup(int) {}
