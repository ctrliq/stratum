package runtime

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/grpc"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// podCRI is containerd with one static etcd, one static apiserver and a
// workload that also names its container etcd. After the first stop, one more
// etcd container turns up, as one a stopping kubelet had already started would.
type podCRI struct {
	runtimeapi.UnimplementedRuntimeServiceServer
	running map[string]string // container id -> name; its sandbox id is the same
	created map[string]bool   // of those, the ones created and not yet started
	starts  string            // a created one whose start is under way
	calls   []string
}

func (c *podCRI) ListPodSandbox(context.Context, *runtimeapi.ListPodSandboxRequest) (*runtimeapi.ListPodSandboxResponse, error) {
	var out []*runtimeapi.PodSandbox
	for id := range c.running {
		source, namespace := "file", "kube-system"
		if id == "workload" {
			source, namespace = "api", "default"
		}
		out = append(out, &runtimeapi.PodSandbox{
			Id:          id,
			Metadata:    &runtimeapi.PodSandboxMetadata{Namespace: namespace, Name: podName(id, c.running[id])},
			Annotations: map[string]string{"kubernetes.io/config.source": source},
		})
	}
	return &runtimeapi.ListPodSandboxResponse{Items: out}, nil
}

func (c *podCRI) ListContainers(context.Context, *runtimeapi.ListContainersRequest) (*runtimeapi.ListContainersResponse, error) {
	var out []*runtimeapi.Container
	for id, name := range c.running {
		state := runtimeapi.ContainerState_CONTAINER_RUNNING
		if c.created[id] {
			state = runtimeapi.ContainerState_CONTAINER_CREATED
		}
		out = append(out, &runtimeapi.Container{
			Id: id, PodSandboxId: id, State: state,
			Metadata: &runtimeapi.ContainerMetadata{Name: name},
		})
	}
	return &runtimeapi.ListContainersResponse{Containers: out}, nil
}

func (c *podCRI) StopContainer(_ context.Context, r *runtimeapi.StopContainerRequest) (*runtimeapi.StopContainerResponse, error) {
	c.calls = append(c.calls, "stop "+r.GetContainerId())
	// As containerd: stopping a container that has not started does nothing.
	if c.created[r.GetContainerId()] {
		return &runtimeapi.StopContainerResponse{}, nil
	}
	delete(c.running, r.GetContainerId())
	if r.GetContainerId() == "etcd-1" {
		c.running["etcd-2"] = "etcd"
	}
	return &runtimeapi.StopContainerResponse{}, nil
}

// RemoveContainer refuses a container that is starting, as containerd does; the
// start has finished by the next listing.
func (c *podCRI) RemoveContainer(_ context.Context, r *runtimeapi.RemoveContainerRequest) (*runtimeapi.RemoveContainerResponse, error) {
	id := r.GetContainerId()
	c.calls = append(c.calls, "remove "+id)
	if id == c.starts {
		delete(c.created, id)
		return nil, errors.New("container is in starting state, can't be removed")
	}
	delete(c.running, id)
	return &runtimeapi.RemoveContainerResponse{}, nil
}

// podName is the sandbox's pod name: kubelet's <manifest name>-<node> for a
// static pod, and another pod's for the "other" one.
func podName(id, container string) string {
	if id == "other" {
		return container + "-backup-cp1"
	}
	return container + "-cp1"
}

// serveCRI serves cri where StopStaticContainers looks for containerd.
func serveCRI(t *testing.T, cri *podCRI) {
	t.Helper()
	// Not t.TempDir: a unix socket's path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "cri")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "cri.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	runtimeapi.RegisterRuntimeServiceServer(srv, cri)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	old := criEndpoint
	t.Cleanup(func() { criEndpoint = old })
	criEndpoint = "unix://" + sock
}

func TestStopStaticContainers(t *testing.T) {
	cri := &podCRI{}
	serveCRI(t, cri)
	cri.running = map[string]string{"api-1": "kube-apiserver", "etcd-1": "etcd", "workload": "etcd", "other": "etcd"}
	if err := StopStaticContainers(t.Context(), "cp1", []string{"kube-apiserver", "etcd"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop api-1", "stop etcd-1", "stop etcd-2"}; !slices.Equal(cri.calls, want) {
		t.Errorf("calls = %q, want %q", cri.calls, want)
	}
}

// A created container's process may already run, and stopping it does nothing:
// it is removed, or stopped once the start that refused the removal is done.
func TestStopStaticContainersRemovesCreatedOnes(t *testing.T) {
	cri := &podCRI{
		running: map[string]string{"api-1": "kube-apiserver", "etcd-0": "etcd"},
		created: map[string]bool{"api-1": true, "etcd-0": true},
		starts:  "etcd-0",
	}
	serveCRI(t, cri)
	if err := StopStaticContainers(t.Context(), "cp1", []string{"kube-apiserver", "etcd"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"remove api-1", "remove etcd-0", "stop etcd-0"}; !slices.Equal(cri.calls, want) {
		t.Errorf("calls = %q, want %q", cri.calls, want)
	}
}
