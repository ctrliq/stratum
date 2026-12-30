package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/ctrliq/stratum/internal/version"
)

// criEndpoint is the CRI socket of the running containerd. A var so tests can
// point it at their own.
var criEndpoint = version.ContainerdSock

// criTimeout bounds one CRI call to it.
const criTimeout = 10 * time.Second

// stopGrace is how long a static pod's container has to exit before containerd
// kills it: kubelet's default termination grace period.
const stopGrace = 30 * time.Second

// createdGrace is how long a created container's start has to finish before the
// container is removed. A var so tests can shorten it.
var createdGrace = 10 * time.Second

// StopStaticContainers stops the containers of the named static pods on node, in
// the order given, and returns once none of them is left to run. It asks
// containerd, which knows of them whatever kubelet has seen. The caller has
// kubelet stopped, or it would start them again.
func StopStaticContainers(ctx context.Context, node string, names []string) error {
	conn, err := grpc.NewClient(criEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	cri := runtimeapi.NewRuntimeServiceClient(conn)
	seen := map[string]time.Time{} // created container id -> when first listed
	for {
		running, err := runningStaticContainers(ctx, cri, node, names)
		if err != nil || len(running) == 0 {
			return err
		}
		// One at a time, listing again in between: nothing later is stopped
		// while an earlier one could still start.
		c := running[0]
		var refused error
		// A created container's process may already run, containerd saying so
		// only after it starts it, and StopContainer ignores one. Removing one
		// that has started kills it at once, so a start is given time to
		// finish and be stopped with its grace. One that never starts is then
		// removed, which containerd refuses while a start is under way.
		if c.GetState() == runtimeapi.ContainerState_CONTAINER_CREATED {
			since, ok := seen[c.GetId()]
			if !ok {
				since = time.Now()
				seen[c.GetId()] = since
			}
			if time.Since(since) >= createdGrace {
				if _, err := cri.RemoveContainer(ctx, &runtimeapi.RemoveContainerRequest{ContainerId: c.GetId()}); err != nil {
					refused = err
				}
			}
		} else if _, err := cri.StopContainer(ctx, &runtimeapi.StopContainerRequest{
			ContainerId: c.GetId(), Timeout: int64(stopGrace.Seconds()),
		}); err != nil {
			return fmt.Errorf("stop %s container %s: %w", c.GetMetadata().GetName(), c.GetId(), err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s still running: %w", c.GetMetadata().GetName(), errors.Join(ctx.Err(), refused))
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// runningStaticContainers is the containers of the named static pods that have
// not exited, ordered as names is. A pod counts only when kubelet read it from
// a manifest file and it has the name kubelet gives one, <name>-<node>, so
// another pod with a container of that name is left alone.
func runningStaticContainers(ctx context.Context, cri runtimeapi.RuntimeServiceClient, node string, names []string) ([]*runtimeapi.Container, error) {
	ctx, cancel := context.WithTimeout(ctx, criTimeout)
	defer cancel()
	pods, err := cri.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{}, grpc.WaitForReady(true))
	if err != nil {
		return nil, fmt.Errorf("list pod sandboxes: %w", err)
	}
	static := map[string]string{} // sandbox id -> pod name
	for _, p := range pods.GetItems() {
		if p.GetMetadata().GetNamespace() == "kube-system" && p.GetAnnotations()["kubernetes.io/config.source"] == "file" {
			static[p.GetId()] = p.GetMetadata().GetName()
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
			pod, ok := static[c.GetPodSandboxId()]
			if ok && state != runtimeapi.ContainerState_CONTAINER_EXITED && c.GetMetadata().GetName() == name &&
				pod == name+"-"+node {
				out = append(out, c)
			}
		}
	}
	return out, nil
}
