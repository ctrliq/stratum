//go:build windows

package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/ctrliq/stratum/internal/interrupt"
	"github.com/ctrliq/stratum/internal/version"
)

// Preflight refuses a host that cannot run a Windows node: a session that is
// not elevated, a release before Windows Server 2025, or one without the
// Containers feature. It then closes the directory the node's three roots
// share, which is the one change it makes, and has to come before
// the start writes anything under it: C:\ProgramData lets any user create a
// directory, and a node started under one a user made would run that user's
// binaries as an administrator.
func Preflight() error {
	if !Elevated() {
		return errors.New("stratum up changes this host and must run elevated: start it from an Administrator PowerShell or command prompt")
	}
	if err := checkWindowsVersion(windows.RtlGetNtVersionNumbers()); err != nil {
		return err
	}
	out, err := systemTool(filepath.Join("WindowsPowerShell", "v1.0", "powershell.exe"), containersFeatureArgs...)
	if err := checkContainersFeature(out, err); err != nil {
		return err
	}
	return secureRoots()
}

// systemTool runs a tool from the Windows system directory, not from PATH,
// which can put another program of its name first, and returns what it
// printed. Its standard error is kept apart, as PowerShell writes progress
// there, and follows the output only when the tool failed.
func systemTool(rel string, args ...string) (string, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	out, err := exec.Command(filepath.Join(dir, rel), args...).Output()
	var failed *exec.ExitError
	if errors.As(err, &failed) {
		out = append(out, failed.Stderr...)
	}
	return string(out), err
}

// secureRoots creates the directory the roots share and the roots, each with
// its own access list.
func secureRoots() error {
	home := filepath.Dir(version.DataDir)
	if err := os.MkdirAll(filepath.Dir(home), 0o755); err != nil {
		return err
	}
	for _, d := range []struct{ path, sddl string }{
		{home, publicDirSDDL},
		{version.DataDir, publicDirSDDL},
		{version.ConfDir, privateDirSDDL},
		{version.RunDir, privateDirSDDL},
	} {
		if err := secureDir(d.path, d.sddl); err != nil {
			return err
		}
	}
	return nil
}

// secureDir makes path a directory with the access list sddl, creating it
// with that list when it is missing. One that exists must be a directory an
// administrator or the system owns: whoever owns a directory can change its
// access list back, and may have filled it already.
func secureDir(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("read the access list for %s: %w", path, err)
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return err
		}
		sa := windows.SecurityAttributes{SecurityDescriptor: sd}
		sa.Length = uint32(unsafe.Sizeof(sa))
		err = windows.CreateDirectory(p, &sa)
		if err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return fmt.Errorf("create %s: %w", path, err)
		}
		fi, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory; remove it and run this again", path)
	}
	if err := checkOwner(path); err != nil {
		return err
	}
	// Setting an access list walks everything under the directory, so one
	// that already stands is left alone.
	if cur, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION); err == nil && daclCurrent(cur.String(), sd.String()) {
		return nil
	}
	// The directory was open to whoever its old access list let in, and a
	// file or directory a user made in it stays that user's, who can open it
	// again. It is closed with a list that is not the wanted one before it is
	// searched, and gets the wanted one only once the search passes, so a
	// refusal repeats on the next start.
	if err := setDACL(path, searchDirSDDL); err != nil {
		return err
	}
	if err := checkTree(path); err != nil {
		return err
	}
	return setDACL(path, sddl)
}

// searchDirSDDL closes a directory to everyone but administrators while
// checkTree searches it. It matches neither list a directory ends with.
const searchDirSDDL = "D:P(A;OICI;FA;;;BA)"

func setDACL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("read the access list for %s: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read the access list for %s: %w", path, err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("set the access list of %s: %w", path, err)
	}
	return nil
}

// checkTree refuses a directory that holds a link or anything an
// administrator or the system does not own. It does not look inside the
// directories containerd and the kubelet fill: image layers and pod volumes
// hold links and files of other owners by design.
func checkTree(root string) error {
	runtimeOwned := []string{filepath.Join(version.DataDir, "containerd"), filepath.Join(version.DataDir, "kubelet")}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Errorf("%s is a link, so what it holds cannot be trusted; remove it and run this again", path)
		}
		if err := checkOwner(path); err != nil {
			return err
		}
		if d.IsDir() && slices.Contains(runtimeOwned, path) {
			return fs.SkipDir
		}
		return nil
	})
}

// trustedDir creates path when it is missing and refuses one that is a link
// or that an administrator or the system does not own.
func trustedDir(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory; remove it and run this again", path)
	}
	return checkOwner(path)
}

// checkOwner refuses a file or directory owned by anyone but the
// Administrators group or the system. One the administrator running this
// owns was made without elevation; it is handed to the Administrators group,
// since the same account without elevation could otherwise open it again and
// the service, which runs as the system, would refuse it.
func checkOwner(path string) error {
	owner, err := fileOwner(path)
	if err != nil {
		return err
	}
	if user, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && owner.Equals(user.User.Sid) {
		admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return err
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, admins, nil, nil, nil); err != nil {
			return fmt.Errorf("give %s to the Administrators group: %w", path, err)
		}
		return nil
	}
	trusted, err := trustedOwner(owner)
	if err != nil {
		return err
	}
	if trusted {
		return nil
	}
	return fmt.Errorf("%s is owned by %s, not by an administrator or the system, so what it holds cannot be trusted; "+
		"remove it and run this again", path, owner.String())
}

func fileOwner(path string) (*windows.SID, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, fmt.Errorf("read the owner of %s: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return nil, fmt.Errorf("read the owner of %s: %w", path, err)
	}
	return owner, nil
}

// trustedOwner reports whether owner is the Administrators group or the
// system.
func trustedOwner(owner *windows.SID) (bool, error) {
	for _, t := range []windows.WELL_KNOWN_SID_TYPE{windows.WinBuiltinAdministratorsSid, windows.WinLocalSystemSid} {
		trusted, err := windows.CreateWellKnownSid(t)
		if err != nil {
			return false, err
		}
		if owner.Equals(trusted) {
			return true, nil
		}
	}
	return false, nil
}

// TrustedBinary refuses a binary that is about to be installed as the one
// the service runs as the system, unless it is a regular file and not a link,
// and neither it nor the directory it is in can be changed by anyone but an
// administrator or the system. It changes nothing.
func TrustedBinary(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file; a link or a directory cannot be trusted as the binary the service runs", path)
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		if err := closedToOthers(p); err != nil {
			return err
		}
	}
	return nil
}

// closedToOthers refuses a file or directory that someone other than an
// administrator or the system owns or may change.
func closedToOthers(path string) error {
	owner, err := fileOwner(path)
	if err != nil {
		return err
	}
	trusted, err := trustedOwner(owner)
	if err != nil {
		return err
	}
	if !trusted {
		return fmt.Errorf("%s is owned by %s, not by the Administrators group or the system, and its owner can change it; "+
			"give it to the Administrators group with `icacls \"%s\" /setowner *S-1-5-32-544`, or stage the binary under %s",
			path, owner.String(), path, version.UpgradeStageDir)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the access list of %s: %w", path, err)
	}
	writers, err := untrustedWriters(sd.String())
	if err != nil {
		return fmt.Errorf("%s cannot be trusted: %w", path, err)
	}
	if len(writers) > 0 {
		return fmt.Errorf("%s can be changed by %s, so what it holds when the service runs it cannot be trusted; "+
			"stage the binary under %s, which only an administrator can write to",
			path, strings.Join(writers, ", "), version.UpgradeStageDir)
	}
	return nil
}

// Elevated reports whether this process runs with an administrator's full
// rights.
func Elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

// Dirs creates a Windows worker's on-disk layout. The directories that hold
// keys and credentials are closed to everyone but administrators and the
// system, which a mode cannot do on Windows.
func Dirs() error {
	if err := secureRoots(); err != nil {
		return err
	}
	for _, d := range []string{version.LogDir, version.BinDir, version.WindowsCNIConfDir(), version.CertsDir} {
		if err := trustedDir(d); err != nil {
			return err
		}
	}
	return securePrivateDirs()
}

func securePrivateDirs() error {
	for _, d := range []string{version.K8sConfDir, version.PKIDir, version.KubeconfigDir, filepath.Join(version.DataDir, "kubelet")} {
		if err := secureDir(d, privateDirSDDL); err != nil {
			return err
		}
	}
	return nil
}

// Prereqs prepares a Windows host on every start: the layout and its access
// lists, which an upgrade may have added to, and the firewall rules. A
// firewall that cannot be changed is warned about, not fatal, as on Linux:
// the node still registers, and the warning carries the command.
func Prereqs(PrereqOptions) error {
	if err := Dirs(); err != nil {
		return err
	}
	for _, r := range windowsFirewallRules() {
		_, _ = systemTool("netsh.exe", r.deleteArgs()...)
		if out, err := systemTool("netsh.exe", r.addArgs()...); err != nil {
			fmt.Printf("  WARN: Windows Firewall: could not allow inbound %s %s: %v: %s; add it with `netsh %s`\n",
				r.Protocol, r.Ports, err, strings.TrimSpace(out), strings.Join(r.addArgs(), " "))
		}
	}
	return nil
}

// TrustPodCIDRs does nothing: pod networking on a Windows node is not
// firewalld's.
func TrustPodCIDRs(string) {}

// WarnClosedNodePorts does nothing: Prereqs opens a Windows node's ports
// itself.
func WarnClosedNodePorts(string, string, NodePortRole) {}

// serviceRestartDelay is how long the Service Control Manager waits before it
// starts a node that exited again, as the systemd unit's RestartSec does.
const serviceRestartDelay = 5 * time.Second

// InstallUnit installs the Windows service that runs argv at boot, or brings
// an installed one up to date. It does not start it: the node is already
// running in this process. A service an administrator disabled is left as it
// is and reported, as a masked systemd unit is.
func InstallUnit(argv []string) error {
	cmdline, err := serviceCommandLine(argv)
	if err != nil {
		return err
	}
	if err := checkServiceBinary(argv[0]); err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to the Service Control Manager: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	switch {
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
		s, err = m.CreateService(ServiceName, argv[0], mgr.Config{
			StartType:   mgr.StartAutomatic,
			DisplayName: serviceDisplayName,
			Description: serviceDescription,
		}, argv[1:]...)
		if err != nil {
			return fmt.Errorf("create the %s service: %w", ServiceName, err)
		}
		defer s.Close()
	case err != nil:
		return fmt.Errorf("open the %s service: %w", ServiceName, err)
	default:
		defer s.Close()
		cfg, err := s.Config()
		if err != nil {
			return fmt.Errorf("read the %s service: %w", ServiceName, err)
		}
		if cfg.StartType == mgr.StartDisabled {
			return fmt.Errorf("the %s service is disabled, not enabling it (enable it with `sc.exe config %s start= auto` if this node should come back after a reboot)",
				ServiceName, ServiceName)
		}
		if cfg.BinaryPathName != cmdline || cfg.StartType != mgr.StartAutomatic {
			cfg.BinaryPathName, cfg.StartType = cmdline, mgr.StartAutomatic
			if err := s.UpdateConfig(cfg); err != nil {
				return fmt.Errorf("update the %s service: %w", ServiceName, err)
			}
		}
	}
	// The source may be registered already; the service runs without it, and
	// its events then only lack a formatted description.
	_ = eventlog.InstallAsEventCreate(ServiceName, eventlog.Error|eventlog.Warning|eventlog.Info)
	return setServiceRecovery(s)
}

// setServiceRecovery has the Service Control Manager start the service again
// whenever it ends without having been asked to stop, a failed start
// included.
func setServiceRecovery(s *mgr.Service) error {
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: serviceRestartDelay}}, 24*60*60); err != nil {
		return fmt.Errorf("set the %s service to restart: %w", ServiceName, err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("set the %s service to restart after a failed start: %w", ServiceName, err)
	}
	return nil
}

// withService runs do on the node's service. installed is false, and do does
// not run, when the host has no such service.
func withService(do func(*mgr.Service) error) (installed bool, err error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, fmt.Errorf("connect to the Service Control Manager: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open the %s service: %w", ServiceName, err)
	}
	defer s.Close()
	return true, do(s)
}

// QueryService reports the node's service as the Service Control Manager has
// it.
func QueryService() (ServiceStatus, error) {
	var st ServiceStatus
	installed, err := withService(func(s *mgr.Service) error {
		status, err := s.Query()
		if err != nil {
			return fmt.Errorf("query the %s service: %w", ServiceName, err)
		}
		st.Running = status.State != svc.Stopped
		cfg, err := s.Config()
		if err != nil {
			return fmt.Errorf("read the %s service: %w", ServiceName, err)
		}
		argv, err := windows.DecomposeCommandLine(cfg.BinaryPathName)
		if err != nil || len(argv) == 0 {
			return fmt.Errorf("read the command line %q of the %s service: %v", cfg.BinaryPathName, ServiceName, err)
		}
		st.Exe = argv[0]
		return nil
	})
	st.Installed = installed
	return st, err
}

// EnsureServiceRestarts sets the service to be started again whenever it
// ends without having been asked to stop. A restart onto a new binary relies
// on it, and an administrator may have changed it since the node was started.
func EnsureServiceRestarts() error {
	installed, err := withService(setServiceRecovery)
	if err == nil && !installed {
		return fmt.Errorf("the %s service is not installed", ServiceName)
	}
	return err
}

// serviceSettle is how long a service is given to reach the state it was
// asked for, and servicePoll how often it is asked.
const (
	serviceSettle = 2 * time.Minute
	servicePoll   = 500 * time.Millisecond
)

func waitServiceState(s *mgr.Service, want svc.State) error {
	deadline := time.Now().Add(serviceSettle)
	for {
		status, err := s.Query()
		if err != nil {
			return fmt.Errorf("query the %s service: %w", ServiceName, err)
		}
		if status.State == want {
			return nil
		}
		if want == svc.Running && status.State == svc.Stopped {
			return fmt.Errorf("the %s service stopped again as it started; see %s", ServiceName, filepath.Join(version.LogDir, "stratum.log"))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the %s service did not get there within %v", ServiceName, serviceSettle)
		}
		time.Sleep(servicePoll)
	}
}

// StartService starts the node's service and waits until it runs. One that
// already runs is left as it is.
func StartService() error {
	installed, err := withService(func(s *mgr.Service) error {
		if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return fmt.Errorf("start the %s service: %w", ServiceName, err)
		}
		return waitServiceState(s, svc.Running)
	})
	if err == nil && !installed {
		return fmt.Errorf("the %s service is not installed", ServiceName)
	}
	return err
}

// StopService stops the node's service and waits until it has stopped,
// which ends containerd, the kubelet and kube-proxy with it. A host without
// the service, or with it stopped, is left as it is.
func StopService() error {
	_, err := withService(func(s *mgr.Service) error {
		if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) &&
			!errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL) {
			return fmt.Errorf("stop the %s service: %w", ServiceName, err)
		}
		return waitServiceState(s, svc.Stopped)
	})
	return err
}

// RemoveService deletes the node's service and the event-log source
// InstallUnit registered for it. Neither being there is not an error. The
// service must have stopped.
func RemoveService() error {
	_, err := withService(func(s *mgr.Service) error {
		if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			return fmt.Errorf("delete the %s service: %w", ServiceName, err)
		}
		return nil
	})
	if lerr := eventlog.Remove(ServiceName); lerr != nil && !errors.Is(lerr, windows.ERROR_FILE_NOT_FOUND) {
		err = errors.Join(err, fmt.Errorf("remove the %s event-log source: %w", ServiceName, lerr))
	}
	return err
}

// RemoveFirewallRules deletes the Windows Firewall rules Prereqs adds, found
// by their names, and returns the names of those it deleted.
func RemoveFirewallRules() ([]string, error) {
	var removed []string
	var failed error
	for _, r := range windowsFirewallRules() {
		if _, err := systemTool("netsh.exe", r.showArgs()...); err != nil {
			continue
		}
		if out, err := systemTool("netsh.exe", r.deleteArgs()...); err != nil {
			failed = errors.Join(failed, fmt.Errorf("delete the Windows Firewall rule %s: %w: %s; delete it with `netsh %s`",
				r.Name, err, strings.TrimSpace(out), strings.Join(r.deleteArgs(), " ")))
			continue
		}
		removed = append(removed, r.Name)
	}
	return removed, failed
}

// checkServiceBinary refuses to register a binary outside Program Files as
// the service: the service runs as the system at every boot, and whoever can
// replace the file it names runs as the system too. Program Files is the
// directory Windows keeps closed to everyone but administrators.
func checkServiceBinary(exe string) error {
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return fmt.Errorf("find Program Files: %w", err)
	}
	if !underDir(exe, programFiles) {
		return fmt.Errorf("%s is not under %s, where only an administrator can replace it; "+
			"copy it to %s and run it from there so this node comes back after a reboot",
			exe, programFiles, version.StratumInstallPath)
	}
	return nil
}

// RunUnderServiceManager runs run. Started by the Service Control Manager, it
// runs it as the service: it reports the service running, sends its output to
// a log file, since a service has no console, and turns the manager's stop or
// shutdown request into the stop an interrupt signal asks for.
func RunUnderServiceManager(run func() error) error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("tell whether the Service Control Manager started this process: %w", err)
	}
	if !isService {
		return run()
	}
	if err := secureRoots(); err != nil {
		return reportToEventLog(err)
	}
	if err := logToFile(filepath.Join(version.LogDir, "stratum.log")); err != nil {
		return reportToEventLog(err)
	}
	h := &serviceHandler{run: run}
	if err := svc.Run(ServiceName, h); err != nil {
		return fmt.Errorf("run as the %s service: %w", ServiceName, err)
	}
	return h.err
}

// reportToEventLog writes a failure that came before the service had a log
// file to the Windows event log, the one place a service with no console can
// still leave it, and returns it.
func reportToEventLog(err error) error {
	if l, lerr := eventlog.Open(ServiceName); lerr == nil {
		_ = l.Error(1, "stratum: "+err.Error())
		_ = l.Close()
	}
	return err
}

// logToFile points this process's standard output and error at path. The
// files os.Stdout and os.Stderr name are replaced in place, so a writer that
// captured either before now follows them.
func logToFile(path string) error {
	if err := trustedDir(filepath.Dir(path)); err != nil {
		return err
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file; remove it and start the service again", path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	for _, h := range []uint32{windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		if err := windows.SetStdHandle(h, windows.Handle(f.Fd())); err != nil {
			return fmt.Errorf("send output to %s: %w", path, err)
		}
	}
	*os.Stdout, *os.Stderr = *f, *f
	return nil
}

type serviceHandler struct {
	run func() error
	err error
}

// Execute runs the node until it returns. A stop request does not end the
// service by itself: it asks the node to stop, and the service ends when the
// node has.
func (h *serviceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	done := make(chan error, 1)
	go func() { done <- h.run() }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	stopping := false
	for {
		select {
		case h.err = <-done:
			// A node asked to stop while it was still starting returns an
			// error that stands for a clean stop. Reported as a failure, it
			// would have the manager start the service again.
			if h.err != nil && !stopping {
				return true, 1
			}
			return false, 0
		case c := <-requests:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				stopping = true
				status <- svc.Status{State: svc.StopPending, WaitHint: uint32(serviceStopWait / time.Millisecond)}
				interrupt.RequestStop()
			}
		}
	}
}

// serviceStopWait is how long the service tells the manager a stop may take.
const serviceStopWait = 30 * time.Second
