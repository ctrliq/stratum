package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// The operator's list is taken as cleaned absolute directories, and a value
// that would mean more than it reads as is refused at start.
func TestParsePVPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      []string
		want    []string
		wantErr string
	}{
		{name: "no values is no allowance", in: nil, want: []string{}},
		{name: "a directory passes through", in: []string{"/mnt/shared"}, want: []string{"/mnt/shared"}},
		{name: "a trailing slash is dropped", in: []string{"/mnt/shared/"}, want: []string{"/mnt/shared"}},
		{name: "doubled slashes and dots are cleaned", in: []string{"/mnt//shared/./a"}, want: []string{"/mnt/shared/a"}},
		{name: "a repeat is kept once", in: []string{"/mnt/shared", "/mnt/shared/"}, want: []string{"/mnt/shared"}},
		{name: "two directories keep their order", in: []string{"/mnt/b", "/mnt/a"}, want: []string{"/mnt/b", "/mnt/a"}},
		{name: "an empty value is refused", in: []string{""}, wantErr: "not an absolute path"},
		{name: "a relative path is refused", in: []string{"mnt/shared"}, wantErr: "not an absolute path"},
		{name: "the root is refused", in: []string{"/"}, wantErr: "the node's root"},
		{name: "a path that cleans to the root is refused", in: []string{"//./"}, wantErr: "the node's root"},
		{name: "a parent element is refused", in: []string{"/mnt/shared/../../etc"}, wantErr: `".." element`},
		{name: "a trailing parent element is refused", in: []string{"/mnt/shared/.."}, wantErr: `".." element`},
		{name: "one bad value refuses the list", in: []string{"/mnt/shared", "/"}, wantErr: "the node's root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePVPaths(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParsePVPaths(%q) = %q, %v; want an error containing %q", tc.in, got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("ParsePVPaths(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
		})
	}
}

// A PV path is allowed only when it is a listed directory or lies inside one,
// counted in whole path elements.
func TestAllowsPVPath(t *testing.T) {
	policy := WritePolicy{PVPaths: []string{"/mnt/shared", "/data/projects/a"}}
	for _, tc := range []struct {
		dir  string
		want bool
	}{
		{"/mnt/shared", true},
		{"/mnt/shared/", true},
		{"/mnt/shared/team-a", true},
		{"/mnt/shared/team-a/deep/er", true},
		{"/mnt//shared/./team-a", true},
		{"/data/projects/a/x", true},

		{"/mnt/shared-evil", false},
		{"/mnt/sharedevil/x", false},
		{"/mnt/share", false},
		{"/mnt", false},
		{"/", false},
		{"", false},
		{"mnt/shared", false},
		{"/data/projects", false},
		{"/data/projects/ab", false},
		{"/mnt/shared/../../etc", false},
		{"/mnt/shared/..", false},
		{"/mnt/shared/team-a/..", false},
		{"/etc/../mnt/shared", false},
		{"/MNT/shared", false},
	} {
		if got := policy.allowsPVPath(tc.dir); got != tc.want {
			t.Errorf("allowsPVPath(%q) = %v, want %v", tc.dir, got, tc.want)
		}
	}
}

// With no list every path is refused, and an entry that would mean "every
// path" allows nothing even on a policy built without ParsePVPaths.
func TestAllowsPVPathRefusesByDefault(t *testing.T) {
	for _, policy := range []WritePolicy{
		{},
		{AllowDestructive: true},
		{PVPaths: []string{""}},
		{PVPaths: []string{"/"}},
	} {
		for _, dir := range []string{"/", "/mnt/shared", "/etc"} {
			if policy.allowsPVPath(dir) {
				t.Errorf("%+v allows %q, want every node path refused", policy, dir)
			}
		}
	}
}

// A pod mounting a claim on a static node-path PV is applied only when the
// PV's path is under a directory the operator listed, for a bound claim, a
// pending one and a claim template alike.
func TestCheckClaimedVolumesHonoursPVPaths(t *testing.T) {
	const refusedTail = "A node path is mounted only under a directory the server's operator " +
		"listed with --allow-pv-path, and this one is under none"
	hostPathPV := func(name, dir string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: dir}},
			},
		}
	}
	localPV := func(name, dir string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: dir}},
			},
		}
	}
	reserved := func(pv *corev1.PersistentVolume, claim string) *corev1.PersistentVolume {
		pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "default", Name: claim}
		return pv
	}
	claim := func(name, volume string) *corev1.PersistentVolumeClaim {
		class := ""
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: volume, StorageClassName: &class},
		}
	}
	podMounting := func(claim string) map[string]any {
		return map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "reader"},
			"spec": map[string]any{
				"containers": []any{map[string]any{"name": "c", "image": "busybox"}},
				"volumes": []any{map[string]any{"name": "data",
					"persistentVolumeClaim": map[string]any{"claimName": claim}}},
			},
		}
	}
	statefulSet := map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"name": "web"},
		"spec": map[string]any{
			"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "c", "image": "busybox"}},
			}},
			"volumeClaimTemplates": []any{map[string]any{
				"metadata": map[string]any{"name": "data"},
				"spec":     map[string]any{"storageClassName": ""},
			}},
		},
	}
	shared := WritePolicy{PVPaths: []string{"/mnt/shared"}}

	for _, tc := range []struct {
		name    string
		policy  WritePolicy
		pvs     []*corev1.PersistentVolume
		claims  []*corev1.PersistentVolumeClaim
		obj     map[string]any
		refused bool
	}{
		{
			name:    "no list: a bound claim on a hostPath PV is refused",
			pvs:     []*corev1.PersistentVolume{hostPathPV("shared-a", "/mnt/shared/a")},
			claims:  []*corev1.PersistentVolumeClaim{claim("data", "shared-a")},
			obj:     podMounting("data"),
			refused: true,
		},
		{
			name:   "a bound claim on a hostPath PV under a listed directory is applied",
			policy: shared,
			pvs:    []*corev1.PersistentVolume{hostPathPV("shared-a", "/mnt/shared/a")},
			claims: []*corev1.PersistentVolumeClaim{claim("data", "shared-a")},
			obj:    podMounting("data"),
		},
		{
			name:   "a bound claim on a local PV under a listed directory is applied",
			policy: shared,
			pvs:    []*corev1.PersistentVolume{localPV("shared-a", "/mnt/shared/a")},
			claims: []*corev1.PersistentVolumeClaim{claim("data", "shared-a")},
			obj:    podMounting("data"),
		},
		{
			name:    "a bound claim on a PV beside the listed directory is refused",
			policy:  shared,
			pvs:     []*corev1.PersistentVolume{hostPathPV("evil", "/mnt/shared-evil")},
			claims:  []*corev1.PersistentVolumeClaim{claim("data", "evil")},
			obj:     podMounting("data"),
			refused: true,
		},
		{
			name:    "a bound claim on a PV that climbs out of the listed directory is refused",
			policy:  shared,
			pvs:     []*corev1.PersistentVolume{hostPathPV("climb", "/mnt/shared/../../etc")},
			claims:  []*corev1.PersistentVolumeClaim{claim("data", "climb")},
			obj:     podMounting("data"),
			refused: true,
		},
		{
			name:    "a bound claim on a local PV outside the listed directory is refused",
			policy:  shared,
			pvs:     []*corev1.PersistentVolume{localPV("disk", "/mnt/disks/vol1")},
			claims:  []*corev1.PersistentVolumeClaim{claim("data", "disk")},
			obj:     podMounting("data"),
			refused: true,
		},
		{
			name:   "a pending claim reserved by a PV under a listed directory is applied",
			policy: shared,
			pvs:    []*corev1.PersistentVolume{reserved(hostPathPV("shared-a", "/mnt/shared/a"), "data")},
			claims: []*corev1.PersistentVolumeClaim{claim("data", "")},
			obj:    podMounting("data"),
		},
		{
			// One allowed PV does not excuse another the same claim could take.
			name:   "a pending claim that could also bind a PV outside the list is refused",
			policy: shared,
			pvs: []*corev1.PersistentVolume{
				hostPathPV("shared-a", "/mnt/shared/a"),
				hostPathPV("etc", "/etc"),
			},
			claims:  []*corev1.PersistentVolumeClaim{claim("data", "")},
			obj:     podMounting("data"),
			refused: true,
		},
		{
			name:   "a claim template that could bind a PV under a listed directory is applied",
			policy: shared,
			pvs:    []*corev1.PersistentVolume{hostPathPV("shared-a", "/mnt/shared/a")},
			obj:    statefulSet,
		},
		{
			name:    "a claim template that could bind a PV outside the list is refused",
			policy:  shared,
			pvs:     []*corev1.PersistentVolume{hostPathPV("etc", "/etc")},
			obj:     statefulSet,
			refused: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(tc.pvs)+len(tc.claims))
			for _, pv := range tc.pvs {
				objs = append(objs, pv)
			}
			for _, c := range tc.claims {
				objs = append(objs, c)
			}
			err := tc.policy.checkClaimedVolumes(context.Background(), k8sfake.NewSimpleClientset(objs...), tc.obj, "default")
			switch {
			case tc.refused && (err == nil || !strings.HasSuffix(err.Error(), refusedTail)):
				t.Errorf("checkClaimedVolumes: %v, want a refusal ending %q", err, refusedTail)
			case !tc.refused && err != nil:
				t.Errorf("checkClaimedVolumes refused an apply it must allow: %v", err)
			}
		})
	}
}
