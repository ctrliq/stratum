package runtime

import (
	"context"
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
			Metadata:    &runtimeapi.PodSandboxMetadata{Namespace: namespace},
			Annotations: map[string]string{"kubernetes.io/config.source": source},
		})
	}
	return &runtimeapi.ListPodSandboxResponse{Items: out}, nil
}

func (c *podCRI) ListContainers(context.Context, *runtimeapi.ListContainersRequest) (*runtimeapi.ListContainersResponse, error) {
	var out []*runtimeapi.Container
	for id, name := range c.running {
		out = append(out, &runtimeapi.Container{
			Id: id, PodSandboxId: id, State: runtimeapi.ContainerState_CONTAINER_RUNNING,
			Metadata: &runtimeapi.ContainerMetadata{Name: name},
		})
	}
	return &runtimeapi.ListContainersResponse{Containers: out}, nil
}

func (c *podCRI) StopContainer(_ context.Context, r *runtimeapi.StopContainerRequest) (*runtimeapi.StopContainerResponse, error) {
	c.calls = append(c.calls, "stop "+r.GetContainerId())
	delete(c.running, r.GetContainerId())
	if r.GetContainerId() == "etcd-1" {
		c.running["etcd-2"] = "etcd"
	}
	return &runtimeapi.StopContainerResponse{}, nil
}

func TestStopStaticContainers(t *testing.T) {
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
	cri := &podCRI{}
	srv := grpc.NewServer()
	runtimeapi.RegisterRuntimeServiceServer(srv, cri)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	old := criEndpoint
	t.Cleanup(func() { criEndpoint = old })
	criEndpoint = "unix://" + sock

	cri.running = map[string]string{"api-1": "kube-apiserver", "etcd-1": "etcd", "workload": "etcd"}
	if err := StopStaticContainers(t.Context(), []string{"kube-apiserver", "etcd"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop api-1", "stop etcd-1", "stop etcd-2"}; !slices.Equal(cri.calls, want) {
		t.Errorf("calls = %q, want %q", cri.calls, want)
	}
}
