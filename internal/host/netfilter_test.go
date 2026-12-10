package host

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeNetfilterHost gives checkNetfilterModules a host whose kernel has the
// modules of loaded already in it, can load those of loadable, and has a
// module tree unless noTree.
func fakeNetfilterHost(t *testing.T, loaded, loadable []string, noTree bool) {
	t.Helper()
	sys, tree := t.TempDir(), t.TempDir()
	for _, m := range loaded {
		if err := os.Mkdir(filepath.Join(sys, m), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if noTree {
		tree = filepath.Join(tree, "absent")
	}
	oldSys, oldTree, oldProbe := sysModule, kernelModuleTree, runModprobe
	sysModule = sys
	kernelModuleTree = func() string { return tree }
	runModprobe = func(module string) error {
		if slices.Contains(loadable, module) {
			return nil
		}
		return errors.New("exit status 1")
	}
	t.Cleanup(func() { sysModule, kernelModuleTree, runModprobe = oldSys, oldTree, oldProbe })
}

func TestCheckNetfilterModules(t *testing.T) {
	all := append(slices.Clone(ciliumRuleModules), "nft_compat")
	without := func(m string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s == m })
	}
	for _, tc := range []struct {
		name     string
		loaded   []string
		loadable []string
		noTree   bool
		existing bool
		// refused names the modules a refusal must list, warned those a
		// warning must.
		refused, warned []string
	}{
		{name: "new node, none available", refused: all},
		{name: "node brought up before, none available", existing: true, warned: all},
		{name: "every module loads", loadable: all},
		{name: "every module is in the kernel already", loaded: all},
		{name: "the legacy tables stand in for the nf_tables bridge", loadable: append(slices.Clone(ciliumRuleModules), "ip_tables")},
		{name: "one rule module missing", loadable: without("xt_TPROXY"), refused: []string{"xt_TPROXY"}},
		{name: "neither backend", loadable: ciliumRuleModules, refused: []string{"nft_compat"}},
		{name: "no module tree for this kernel, as on a container node", noTree: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeNetfilterHost(t, tc.loaded, tc.loadable, tc.noTree)
			var err error
			out := quiet(t, func() { err = checkNetfilterModules(tc.existing) })
			if len(tc.refused) == 0 && err != nil {
				t.Fatalf("checkNetfilterModules = %v, want no refusal", err)
			}
			if len(tc.refused) > 0 {
				if err == nil {
					t.Fatal("checkNetfilterModules = nil, want a refusal: Cilium cannot install its rules on this node")
				}
				requireModuleAdvice(t, err.Error(), tc.refused, all)
			}
			if len(tc.warned) == 0 && out != "" {
				t.Errorf("printed %q, want nothing", out)
			}
			if len(tc.warned) > 0 {
				if !strings.Contains(out, "WARN") {
					t.Errorf("printed %q, want a WARN line", out)
				}
				requireModuleAdvice(t, out, tc.warned, all)
			}
		})
	}
}

// requireModuleAdvice fails unless msg lists exactly the modules of want out
// of all, and names the package that holds them on Rocky Linux and RHEL 10.
func requireModuleAdvice(t *testing.T, msg string, want, all []string) {
	t.Helper()
	for _, m := range all {
		if got := strings.Contains(msg, m); got != slices.Contains(want, m) {
			t.Errorf("message lists %s: %v, want %v\n%s", m, got, !got, msg)
		}
	}
	if !strings.Contains(msg, "kernel-modules-extra") {
		t.Errorf("message does not name the kernel-modules-extra package:\n%s", msg)
	}
}

// Prereqs refuses a new node whose kernel lacks a module Cilium's rules need,
// and only warns a node that was brought up before, whose pods a refusal would
// stop. It checks before selinux.Ensure, so a refused node has not had its
// files relabelled.
func TestPrereqsChecksTheNetfilterModulesBeforeTheSELinuxRelabel(t *testing.T) {
	src, err := os.ReadFile("host.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)[strings.Index(string(src), "func linuxPrereqs("):]
	body = body[:strings.Index(body, "\n}\n")]
	refusal := "if err := checkNetfilterModules(o.Existing); err != nil {\n\t\treturn err\n"
	check, relabel := strings.Index(body, refusal), strings.Index(body, "selinux.Ensure(")
	if check < 0 {
		t.Errorf("Prereqs does not return the error of checkNetfilterModules(o.Existing); want it to refuse a new node without the modules, and only warn a node that was brought up before")
	} else if relabel < 0 || relabel < check {
		t.Errorf("Prereqs calls checkNetfilterModules at %d and selinux.Ensure at %d; want both, the check first, so a refused node has not had its files relabelled", check, relabel)
	}
}
