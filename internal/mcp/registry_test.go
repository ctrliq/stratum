package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/registry"
	"github.com/ctrliq/stratum/internal/version"
)

// configuredSchemaTag reads the Configured field's jsonschema tag off a
// registry tool's output struct, so the pin follows the real tag.
func configuredSchemaTag(t *testing.T, out any) string {
	t.Helper()
	f, ok := reflect.TypeOf(out).FieldByName("Configured")
	if !ok {
		t.Fatalf("%T has no Configured field", out)
	}
	return f.Tag.Get("jsonschema")
}

// redirectRegistryPaths points the registry paths at a temp tree so the MCP
// registry handlers act on test files only — never the node's real
// /etc/containerd or /etc/stratum.
func redirectRegistryPaths(t *testing.T) (certsDir, regYaml string) {
	t.Helper()
	root := t.TempDir()
	certsDir = filepath.Join(root, "certs.d")
	regYaml = filepath.Join(root, "registries.yaml")
	oc, od, or := version.CertsDir, version.ContainerdConfD, version.RegistriesConfig
	t.Cleanup(func() { version.CertsDir, version.ContainerdConfD, version.RegistriesConfig = oc, od, or })
	version.CertsDir = certsDir
	version.ContainerdConfD = filepath.Join(root, "conf.d", "stratum-registry.toml")
	version.RegistriesConfig = regYaml
	return certsDir, regYaml
}

// TestRegistryToolsConfigsOnly pins that registry_apply and registry_check agree
// on a configs-only file: both report configured=true (a configs-only file
// must count as configured, and apply must keep it, not silently drop it).
func TestRegistryToolsConfigsOnly(t *testing.T) {
	fakeStratumHost(t)
	_, regYaml := redirectRegistryPaths(t)
	if err := os.WriteFile(regYaml, []byte("configs:\n  \"registry.corp:5000\":\n    auth: {username: u, password: p}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, applyOut, err := RegistryApplyHandler()(ctx, nil, RegistryApplyIn{})
	if err != nil {
		t.Fatal(err)
	}
	if !applyOut.Configured {
		t.Errorf("registry_apply on a configs-only file reported configured=false: %+v", applyOut)
	}
	if len(applyOut.Registries) != 1 || applyOut.Registries[0] != "registry.corp:5000" {
		t.Errorf("registry_apply Registries = %v, want [registry.corp:5000]", applyOut.Registries)
	}

	_, checkOut, err := RegistryCheckHandler()(ctx, nil, RegistryCheckIn{})
	if err != nil {
		t.Fatal(err)
	}
	if !checkOut.Configured {
		t.Errorf("registry_check on a configs-only file reported configured=false: %+v", checkOut)
	}
	var found bool
	for _, row := range checkOut.Configs {
		if row.Registry == "registry.corp:5000" {
			found = true
			if !row.HasAuth {
				t.Errorf("configs row for registry.corp:5000 should report credentials: %+v", row)
			}
		}
	}
	if !found {
		t.Errorf("registry_check should list registry.corp:5000 under configs, got %+v", checkOut.Configs)
	}
}

// TestRegistryToolsEmptyFileAgree pins that an empty registries.yaml makes BOTH
// tools report configured=false with the shared NothingConfigured sentence, so
// their answers cannot drift apart again.
func TestRegistryToolsEmptyFileAgree(t *testing.T) {
	fakeStratumHost(t)
	_, regYaml := redirectRegistryPaths(t)
	if err := os.WriteFile(regYaml, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, applyOut, err := RegistryApplyHandler()(ctx, nil, RegistryApplyIn{})
	if err != nil {
		t.Fatal(err)
	}
	if applyOut.Configured {
		t.Errorf("empty file reported configured=true: %+v", applyOut)
	}
	if !strings.Contains(applyOut.Note, registry.NothingConfigured) {
		t.Errorf("apply note should carry the shared nothing-configured sentence, got %q", applyOut.Note)
	}

	_, checkOut, err := RegistryCheckHandler()(ctx, nil, RegistryCheckIn{})
	if err != nil {
		t.Fatal(err)
	}
	if checkOut.Configured {
		t.Errorf("empty file reported configured=true: %+v", checkOut)
	}
	if !strings.Contains(checkOut.Note, registry.NothingConfigured) {
		t.Errorf("check note should carry the shared nothing-configured sentence, got %q", checkOut.Note)
	}
}

// TestRegistryToolsAuthlessConfigsIsNothing pins the predicate agreement on its
// sharp edge: a configs entry that carries neither auth nor TLS configures
// nothing, so BOTH tools must report configured=false with the shared note.
func TestRegistryToolsAuthlessConfigsIsNothing(t *testing.T) {
	fakeStratumHost(t)
	_, regYaml := redirectRegistryPaths(t)
	if err := os.WriteFile(regYaml, []byte("configs:\n  \"registry.corp:5000\": {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, applyOut, err := RegistryApplyHandler()(ctx, nil, RegistryApplyIn{})
	if err != nil {
		t.Fatal(err)
	}
	if applyOut.Configured {
		t.Errorf("apply reported configured=true for a configs entry with neither auth nor TLS: %+v", applyOut)
	}
	_, checkOut, err := RegistryCheckHandler()(ctx, nil, RegistryCheckIn{})
	if err != nil {
		t.Fatal(err)
	}
	if checkOut.Configured {
		t.Errorf("check reported configured=true for a configs entry with neither auth nor TLS: %+v", checkOut)
	}
	if !strings.Contains(checkOut.Note, registry.NothingConfigured) {
		t.Errorf("check note should carry the shared nothing-configured sentence, got %q", checkOut.Note)
	}
}

// TestRegistryToolsWildcardCredentialsWarn pins that both tools say configs."*"
// credentials are not applied, and that registry_check does not report the
// catch-all entry as carrying credentials. With credentials alone the file
// configures nothing, and the check note still carries the warning.
func TestRegistryToolsWildcardCredentialsWarn(t *testing.T) {
	for _, tc := range []struct {
		name, yaml     string
		wantConfigured bool
	}{
		{"credentials and CA", "configs:\n  \"*\":\n    auth: {username: u, password: p}\n    tls: {ca_file: /etc/pki/ca.crt}\n", true},
		{"credentials only", "configs:\n  \"*\":\n    auth: {username: u, password: p}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeStratumHost(t)
			_, regYaml := redirectRegistryPaths(t)
			if err := os.WriteFile(regYaml, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()

			_, applyOut, err := RegistryApplyHandler()(ctx, nil, RegistryApplyIn{})
			if err != nil {
				t.Fatal(err)
			}
			if applyOut.Configured != tc.wantConfigured {
				t.Errorf("registry_apply configured = %v, want %v", applyOut.Configured, tc.wantConfigured)
			}
			if !slices.Contains(applyOut.Warnings, registry.WildcardCredentialsIgnored) {
				t.Errorf("registry_apply warnings = %v, want the wildcard-credentials warning", applyOut.Warnings)
			}

			_, checkOut, err := RegistryCheckHandler()(ctx, nil, RegistryCheckIn{})
			if err != nil {
				t.Fatal(err)
			}
			if checkOut.Configured != tc.wantConfigured {
				t.Errorf("registry_check configured = %v, want %v", checkOut.Configured, tc.wantConfigured)
			}
			if !strings.Contains(checkOut.Note, registry.WildcardCredentialsIgnored) {
				t.Errorf("registry_check note = %q, want the wildcard-credentials warning", checkOut.Note)
			}
			for _, row := range checkOut.Configs {
				if row.Registry == "*" && row.HasAuth {
					t.Errorf("registry_check reports credentials it will not apply: %+v", row)
				}
			}
		})
	}
}

// TestRegistryConfiguredSchemaStrings pins the jsonschema descriptions of the
// `configured` fields: they must say "mirrors or credentials" (a plain
// "registries.yaml was present" is wrong once a file can exist and still
// configure nothing).
func TestRegistryConfiguredSchemaStrings(t *testing.T) {
	for _, row := range []struct {
		typeName string
		out      any
		want     string
	}{
		{"RegistryApplyOut", RegistryApplyOut{}, "registries.yaml has mirrors or registry credentials/TLS, and they were applied"},
		{"RegistryCheckOut", RegistryCheckOut{}, "false when registries.yaml is absent or configures nothing, which is the common case"},
	} {
		if got := configuredSchemaTag(t, row.out); got != row.want {
			t.Errorf("%s.Configured jsonschema = %q, want %q", row.typeName, got, row.want)
		}
	}
}

// Neither registry tool returns a credential written into a mirror URL, in a
// row, a note or a warning, and both say one was left out.
func TestRegistryToolsNeverReturnURLCredentials(t *testing.T) {
	fakeStratumHost(t)
	certsDir, regYaml := redirectRegistryPaths(t)
	const yaml = `mirrors:
  docker.io:
    endpoint: ["https://bob:hunter2@mirror:5000", "https://mirror:5000?token=hunter2"]
configs:
  "mirror:5000":
    tls: {insecure_skip_verify: true}
`
	if err := os.WriteFile(regYaml, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	_, applyOut, err := RegistryApplyHandler()(t.Context(), nil, RegistryApplyIn{})
	if err != nil {
		t.Fatal(err)
	}
	_, checkOut, err := RegistryCheckHandler()(t.Context(), nil, RegistryCheckIn{})
	if err != nil {
		t.Fatal(err)
	}
	for tool, out := range map[string]any{"registry_apply": applyOut, "registry_check": checkOut} {
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "bob") {
			t.Errorf("%s returned the credential: %s", tool, raw)
		}
		if !strings.Contains(string(raw), "containerd never sends it") {
			t.Errorf("%s does not say a credential was left out: %s", tool, raw)
		}
	}
	if want := []string{"https://mirror:5000", "https://mirror:5000"}; len(checkOut.Mirrors) != 1 || !slices.Equal(checkOut.Mirrors[0].Endpoints, want) {
		t.Errorf("registry_check mirrors = %+v, want endpoints %q", checkOut.Mirrors, want)
	}
	toml, err := os.ReadFile(filepath.Join(certsDir, "docker.io", "hosts.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(toml), "hunter2") {
		t.Errorf("hosts.toml holds the credential:\n%s", toml)
	}
}

// A file whose only entry is left out configures nothing, and registry_check
// still says why.
func TestRegistryCheckExplainsAFileLeftWithNothing(t *testing.T) {
	fakeStratumHost(t)
	_, regYaml := redirectRegistryPaths(t)
	if err := os.WriteFile(regYaml, []byte("mirrors:\n  \"https://bob:hun/ter2@mirror\": {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, out, err := RegistryCheckHandler()(t.Context(), nil, RegistryCheckIn{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Configured || !strings.Contains(out.Note, registry.NothingConfigured) ||
		!strings.Contains(out.Note, "a mirrors entry is ignored") || strings.Contains(out.Note, "bob") {
		t.Errorf("registry_check = %+v, want nothing configured and a warning without the credential", out)
	}
}
