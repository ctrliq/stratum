package runtime

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// stopGrace is how long a static pod's container has to exit before containerd
// kills it: kubelet's default termination grace period.
const stopGrace = 30 * time.Second

// StopStaticContainers stops the running containers of the named static pods,
// in the order given, and returns once none of them runs. It asks containerd,
// which knows of them whatever kubelet has seen. The caller has kubelet
// stopped, or it would start them again.
func StopStaticContainers(ctx context.Context, names []string) error {
	conn, err := grpc.NewClient(criEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	cri := runtimeapi.NewRuntimeServiceClient(conn)
	for {
		running, err := runningStaticContainers(ctx, cri, names)
		if err != nil || len(running) == 0 {
			return err
		}
		for _, c := range running {
			if _, err := cri.StopContainer(ctx, &runtimeapi.StopContainerRequest{
				ContainerId: c.GetId(), Timeout: int64(stopGrace.Seconds()),
			}); err != nil {
				return fmt.Errorf("stop %s container %s: %w", c.GetMetadata().GetName(), c.GetId(), err)
			}
		}
		// Listed again rather than trusted.
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s still running: %w", running[0].GetMetadata().GetName(), ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// runningStaticContainers is the containers of the named static pods that have
// not exited, ordered as names is. A pod counts only when kubelet read it from
// a manifest file, so a workload's container of the same name is left alone.
func runningStaticContainers(ctx context.Context, cri runtimeapi.RuntimeServiceClient, names []string) ([]*runtimeapi.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, criTimeout)
	defer cancel()
	pods, err := cri.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{}, grpc.WaitForReady(true))
	if err != nil {
		return nil, fmt.Errorf("list pod sandboxes: %w", err)
	}
	static := map[string]bool{}
	for _, p := range pods.GetItems() {
		if p.GetMetadata().GetNamespace() == "kube-system" && p.GetAnnotations()["kubernetes.io/config.source"] == "file" {
			static[p.GetId()] = true
		}
	}
	all, err := cri.ListContainers(ctx, &runtimeapi.ListContainersRequest{})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []*runtimeapi.Container
	for _, name := range names {
		for _, c := range all.GetContainers() {
			state := c.GetState()
			alive := state == runtimeapi.ContainerState_CONTAINER_RUNNING || state == runtimeapi.ContainerState_CONTAINER_UNKNOWN
			if alive && static[c.GetPodSandboxId()] && c.GetMetadata().GetName() == name {
				out = append(out, c)
			}
		}
	}
	return out, nil
}
