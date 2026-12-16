package node

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type RuntimeEvidence struct {
	Pods      coreclient.PodsGetter
	Runtime   runtimeapi.RuntimeServiceClient
	Resources podresources.PodResourcesListerClient
	NodeName  string
}

func (e RuntimeEvidence) Binding(ctx context.Context, lease Lease) (*Binding, error) {
	resources, err := e.Resources.List(ctx, &podresources.ListPodResourcesRequest{})
	if err != nil {
		return nil, err
	}
	for _, pod := range resources.PodResources {
		for _, container := range pod.Containers {
			// Kubelet can report one ContainerDevices entry per allocated ID.
			// Match the entire set of IDs for this resource in this container.
			var ids []string
			for _, device := range container.Devices {
				if device.ResourceName == lease.Resource {
					ids = append(ids, device.DeviceIds...)
				}
			}
			slices.Sort(ids)
			if len(ids) == 0 || !slices.Equal(slices.Compact(ids), lease.IDs) {
				continue
			}
			record, err := e.Pods.Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			if record.Spec.NodeName != e.NodeName || record.UID == "" {
				return nil, errors.New("pod is not bound to this node")
			}
			binding := Binding{
				Namespace: pod.Namespace, PodName: pod.Name, PodUID: string(record.UID),
				ContainerName: container.Name,
			}
			return e.matchInstance(ctx, lease, binding)
		}
	}
	return nil, nil
}

func (e RuntimeEvidence) matchInstance(ctx context.Context, lease Lease, binding Binding) (*Binding, error) {
	containers, err := e.containers(ctx, binding)
	if err != nil {
		return nil, err
	}
	for _, container := range containers {
		status, err := e.Runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{
			ContainerId: container.Id,
		})
		if err != nil {
			return nil, err
		}
		for _, mount := range status.GetStatus().GetMounts() {
			if mount.HostPath == lease.Config() {
				return &binding, nil
			}
		}
	}
	return nil, nil
}

func (e RuntimeEvidence) containers(ctx context.Context, binding Binding) ([]*runtimeapi.Container, error) {
	response, err := e.Runtime.ListContainers(ctx, &runtimeapi.ListContainersRequest{
		Filter: &runtimeapi.ContainerFilter{LabelSelector: map[string]string{
			"io.kubernetes.pod.uid":        binding.PodUID,
			"io.kubernetes.container.name": binding.ContainerName,
		}},
	})
	if err != nil {
		return nil, err
	}
	return response.Containers, nil
}

func (e RuntimeEvidence) Ended(ctx context.Context, lease Lease) (bool, error) {
	if lease.Binding == nil {
		return false, errors.New("lease has no verified runtime binding")
	}
	binding := *lease.Binding
	pod, err := e.Pods.Pods(binding.Namespace).Get(ctx, binding.PodName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if pod != nil && string(pod.UID) == binding.PodUID && pod.Status.Phase != corev1.PodFailed &&
		pod.Status.Phase != corev1.PodSucceeded {
		return false, nil
	}
	resources, err := e.Resources.List(ctx, &podresources.ListPodResourcesRequest{})
	if err != nil {
		return false, err
	}
	for _, pod := range resources.PodResources {
		for _, container := range pod.Containers {
			for _, device := range container.Devices {
				if device.ResourceName != lease.Resource {
					continue
				}
				for _, id := range device.DeviceIds {
					if slices.Contains(lease.IDs, id) {
						return false, nil
					}
				}
			}
		}
	}
	containers, err := e.containers(ctx, binding)
	if err != nil {
		return false, err
	}
	for _, container := range containers {
		if container.State != runtimeapi.ContainerState_CONTAINER_EXITED {
			return false, nil
		}
		// Query the status again after List so an unknown or stale runtime
		// instance cannot authorize cleanup.
		status, err := e.Runtime.ContainerStatus(ctx, &runtimeapi.ContainerStatusRequest{
			ContainerId: container.Id,
		})
		if err != nil {
			return false, err
		}
		if status.Status == nil {
			return false, fmt.Errorf("runtime omitted status for %q", container.Id)
		}
		if status.Status.State != runtimeapi.ContainerState_CONTAINER_EXITED {
			return false, nil
		}
	}
	return true, nil
}
