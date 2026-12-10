//go:build windows

package version

import "testing"

func TestWindowsLayout(t *testing.T) {
	for _, tt := range []struct{ name, got, want string }{
		{"ConfDir", ConfDir, `C:\ProgramData\stratum\etc`},
		{"DataDir", DataDir, `C:\ProgramData\stratum\data`},
		{"RunDir", RunDir, `C:\ProgramData\stratum\run`},
		{"PKIDir", PKIDir, `C:\ProgramData\stratum\data\pki`},
		{"BinDir", BinDir, `C:\ProgramData\stratum\data\bin`},
		{"K8sConfDir", K8sConfDir, `C:\ProgramData\stratum\data\config`},
		{"RegistriesConfig", RegistriesConfig, `C:\ProgramData\stratum\etc\registries.yaml`},
		{"StartLockPath", StartLockPath, `C:\ProgramData\stratum\run-start.lock`},
		{"ControlSocket", ControlSocket, `C:\ProgramData\stratum\run\stratum.sock`},
		{"StratumInstallPath", StratumInstallPath, `C:\Program Files\stratum\stratum.exe`},
		{"ContainerdSock", ContainerdSock, "npipe:////./pipe/stratum-containerd"},
		{"ContainerdAddress", ContainerdAddress, `\\.\pipe\stratum-containerd`},
		{"Exe", Exe("kubelet"), "kubelet.exe"},
		{"CertsDir", CertsDir, `C:\ProgramData\stratum\etc\containerd\certs.d`},
		{"ContainerdConfD", ContainerdConfD, `C:\ProgramData\stratum\etc\containerd\conf.d\stratum-registry.toml`},
		{"WindowsCNIConfDir", WindowsCNIConfDir(), `C:\ProgramData\stratum\data\cni\net.d`},
	} {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestSetRootsRebasesTheRegistryPaths(t *testing.T) {
	data, conf, run := DataDir, ConfDir, RunDir
	t.Cleanup(func() { SetRoots(data, conf, run) })
	SetRoots(`D:\x\data`, `D:\x\etc`, `D:\x\run`)
	if want := `D:\x\etc\containerd\certs.d`; CertsDir != want {
		t.Errorf("CertsDir = %q; want %q", CertsDir, want)
	}
	if want := `D:\x\etc\containerd\conf.d\stratum-registry.toml`; ContainerdConfD != want {
		t.Errorf("ContainerdConfD = %q; want %q", ContainerdConfD, want)
	}
}
