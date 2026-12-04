package certs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ctrliq/stratum/internal/host"
	"github.com/ctrliq/stratum/internal/pki"
)

func stubEtcdProbe(t *testing.T, byIP map[string]pki.EtcdRemoteTrust) {
	t.Helper()
	old := probeEtcdTrust
	t.Cleanup(func() { probeEtcdTrust = old })
	probeEtcdTrust = func(ip string) pki.EtcdRemoteTrust { return byIP[ip] }
}

func TestEtcdAcceptsRootClientsNamesEachOpenControlPlane(t *testing.T) {
	prep(t)
	me, _ := host.NodeName()
	cs := fake.NewSimpleClientset(cpNode(me, "10.0.0.1", true), cpNode("cp2", "10.0.0.2", true),
		cpNode("cp3", "10.0.0.3", true), cpNode("w1", "10.0.0.9", false))
	stubEtcdMemberIPs(t, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, nil)
	migrated := pki.EtcdRemoteTrust{TrustsEtcdAnchor: true, LeafUnderEtcdCA: true}

	stubEtcdProbe(t, map[string]pki.EtcdRemoteTrust{"10.0.0.1": migrated, "10.0.0.2": migrated, "10.0.0.3": migrated})
	open, err := EtcdAcceptsRootClients(context.Background(), cs)
	if err != nil || len(open) != 0 {
		t.Fatalf("every member migrated: %v, %v; want none open", open, err)
	}

	stubEtcdProbe(t, map[string]pki.EtcdRemoteTrust{
		"10.0.0.1": migrated,
		"10.0.0.2": {TrustsEtcdAnchor: true, TrustsRoot: true, LeafUnderRoot: true},
		"10.0.0.3": {Err: errors.New("connection refused")},
	})
	open, err = EtcdAcceptsRootClients(context.Background(), cs)
	want := []string{"cp2 (" + pki.EtcdStateTrustBoth + ")", "cp3 (" + pki.EtcdStateUnknown + ": connection refused)"}
	if err != nil || !slices.Equal(open, want) {
		t.Errorf("open = %q, %v; want %q", open, err, want)
	}

	stubEtcdProbe(t, map[string]pki.EtcdRemoteTrust{
		"10.0.0.1": {TrustsEtcdAnchor: true, TrustsRoot: true, LeafUnderEtcdCA: true},
		"10.0.0.2": migrated, "10.0.0.3": migrated,
	})
	open, err = EtcdAcceptsRootClients(context.Background(), cs)
	if want := []string{me + " (" + pki.EtcdStateIssueNew + ")"}; err != nil || !slices.Equal(open, want) {
		t.Errorf("leaves reissued, root still trusted: %q, %v; want %q", open, err, want)
	}
}

func TestEtcdAcceptsRootClientsRefusesAnUnlistedMember(t *testing.T) {
	prep(t)
	me, _ := host.NodeName()
	cs := fake.NewSimpleClientset(cpNode(me, "10.0.0.1", true))
	stubEtcdMemberIPs(t, []string{"10.0.0.1", "10.0.0.2"}, nil)
	stubEtcdProbe(t, nil)
	if _, err := EtcdAcceptsRootClients(context.Background(), cs); err == nil || !strings.Contains(err.Error(), "10.0.0.2") {
		t.Errorf("an etcd member that is no labelled control plane: %v, want a refusal naming it", err)
	}
}

func TestEtcdAcceptsRootClientsRefusesOffAControlPlane(t *testing.T) {
	prep(t)
	cs := fake.NewSimpleClientset(cpNode("cp1", "10.0.0.1", true))
	if _, err := EtcdAcceptsRootClients(context.Background(), cs); err == nil {
		t.Error("run from a node that is not a control plane: no error")
	}
}

func TestCARotationInProgress(t *testing.T) {
	rotation := func(complete string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: caRotationStateName, Namespace: caNamespace},
			Data: map[string]string{"complete": complete}}
	}
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		want    string
	}{
		{"no record", nil, ""},
		{"complete", []runtime.Object{rotation("true")}, ""},
		{"unfinished", []runtime.Object{rotation("false")}, "the cluster's CA rotation is not complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prep(t)
			got, err := CARotationInProgress(context.Background(), fake.NewSimpleClientset(tc.objects...))
			if err != nil || got != tc.want {
				t.Errorf("CARotationInProgress = %q, %v; want %q", got, err, tc.want)
			}
		})
	}

	t.Run("unreadable record", func(t *testing.T) {
		prep(t)
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver unreachable")
		})
		if _, err := CARotationInProgress(context.Background(), cs); err == nil ||
			err.Error() != "read the cluster's CA rotation state: apiserver unreachable" {
			t.Errorf("CARotationInProgress = %v, want the read failure", err)
		}
	})

	t.Run("this node mid-rotation", func(t *testing.T) {
		prep(t)
		if err := pki.RotateCAMaterial(false); err != nil {
			t.Fatal(err)
		}
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			t.Error("the cluster record was read though this node is mid-rotation")
			return false, nil, nil
		})
		got, err := CARotationInProgress(context.Background(), cs)
		if err != nil || got != "this node is in phase "+RotationPhase() || !strings.Contains(got, "trust-new") {
			t.Errorf("CARotationInProgress = %q, %v; want this node's trust-new phase", got, err)
		}
	})
}
