//go:build !windows

package version

import "testing"

func TestExeAddsNoSuffix(t *testing.T) {
	if got := Exe("kubelet"); got != "kubelet" {
		t.Fatalf("Exe = %q, want kubelet", got)
	}
}

func TestContainerdAddressIsTheSocketPath(t *testing.T) {
	if ContainerdSock != "unix://"+ContainerdAddress {
		t.Fatalf("ContainerdSock %q is not unix:// plus ContainerdAddress %q", ContainerdSock, ContainerdAddress)
	}
}

func TestInstallPathIsUnderUsrLocalBin(t *testing.T) {
	if StratumInstallPath != "/usr/local/bin/stratum" {
		t.Fatalf("StratumInstallPath = %q, want /usr/local/bin/stratum", StratumInstallPath)
	}
}
