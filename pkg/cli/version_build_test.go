package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/ctrliq/stratum/internal/version"
)

// `version --build` prints the build ID alone: the cluster upgrade reads it
// from the staged binary to pin every node to one build, and the release
// stamp cannot do that -- every untagged commit before a release shares it.
func TestVersionBuildPrintsTheBuildID(t *testing.T) {
	old := version.BuildID
	version.BuildID = "0123abcd-dirty-feedbeef"
	t.Cleanup(func() { version.BuildID = old })

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	cmd := newVersionCommand(rootConfig{displayVersion: "v1.37.1-stratum.0"})
	cmd.SetArgs([]string{"--build"})
	runErr := cmd.Execute()
	w.Close()
	os.Stdout = stdout
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatal(runErr)
	}
	if got := strings.TrimSpace(string(out)); got != "0123abcd-dirty-feedbeef" {
		t.Errorf("version --build printed %q, want the build ID alone", got)
	}
}

// `version --engine` prints the engine release alone, whatever the top line
// says: an importer replaces the top line with its own product version, and an
// upgrade asks the stratum it backs up which engine release it is so a
// rollback knows what it restores.
func TestVersionEnginePrintsTheEngineRelease(t *testing.T) {
	old := version.StratumVersion
	version.StratumVersion = "v1.37.1-stratum.0-rc.2"
	t.Cleanup(func() { version.StratumVersion = old })

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	cmd := newVersionCommand(rootConfig{displayVersion: "v9.9.9-importer.0"})
	cmd.SetArgs([]string{"--engine"})
	runErr := cmd.Execute()
	w.Close()
	os.Stdout = stdout
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatal(runErr)
	}
	if got := strings.TrimSpace(string(out)); got != "v1.37.1-stratum.0-rc.2" {
		t.Errorf("version --engine printed %q, want the engine release alone", got)
	}
}
