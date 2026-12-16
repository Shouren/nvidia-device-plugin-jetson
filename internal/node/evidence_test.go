package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type independentHTTP func(*http.Request) (*http.Response, error)

func (f independentHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type independentResources struct {
	podresources.PodResourcesListerClient
	pods []*podresources.PodResources
	err  error
}

func (r *independentResources) List(context.Context, *podresources.ListPodResourcesRequest, ...grpc.CallOption) (*podresources.ListPodResourcesResponse, error) {
	return &podresources.ListPodResourcesResponse{PodResources: r.pods}, r.err
}

type independentCRI struct {
	runtimeapi.RuntimeServiceClient
	containers map[string][]*runtimeapi.Container
	statuses   map[string]*runtimeapi.ContainerStatus
	err        error
}

func (r *independentCRI) ListContainers(_ context.Context, req *runtimeapi.ListContainersRequest, _ ...grpc.CallOption) (*runtimeapi.ListContainersResponse, error) {
	if req.Filter.LabelSelector["io.kubernetes.container.name"] != "main" {
		return nil, errors.New("CRI filter didn't include container name")
	}
	return &runtimeapi.ListContainersResponse{Containers: r.containers[req.Filter.LabelSelector["io.kubernetes.pod.uid"]]}, r.err
}
func (r *independentCRI) ContainerStatus(_ context.Context, req *runtimeapi.ContainerStatusRequest, _ ...grpc.CallOption) (*runtimeapi.ContainerStatusResponse, error) {
	return &runtimeapi.ContainerStatusResponse{Status: r.statuses[req.ContainerId]}, r.err
}

func TestIndependentRuntimeEvidenceIdentityAndRelease(t *testing.T) {
	ctx := context.Background()
	podIdentity, phase := "old-uid", "Running"
	httpClient := &http.Client{Transport: independentHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/v1/namespaces/default/pods/job" {
			t.Errorf("lookup didn't use namespace/name: %s", req.URL.Path)
		}
		var body string
		status := 200
		if podIdentity == "" {
			status = 404
			body = `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`
		} else {
			body = fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"default","name":"job","uid":%q},"spec":{"nodeName":"test-node"},"status":{"phase":%q}}`, podIdentity, phase)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: map[string][]string{"Content-Type": {"application/json"}}}, nil
	})}
	pods, err := coreclient.NewForConfigAndClient(&rest.Config{Host: "http://localhost"}, httpClient)
	if err != nil {
		t.Fatal(err)
	}

	lease := Lease{Directory: filepath.Join(t.TempDir(), "old-generation"), Resource: "example.test/gpumem", IDs: []string{"mem-01", "mem-02"}}
	devices := []*podresources.ContainerDevices{
		{ResourceName: lease.Resource, DeviceIds: []string{"mem-02"}},
		{ResourceName: "example.com/another-resource", DeviceIds: []string{"other-01"}},
		{ResourceName: lease.Resource, DeviceIds: []string{"mem-01"}},
	}
	resources := &independentResources{pods: []*podresources.PodResources{{
		Name: "job", Namespace: "default", Containers: []*podresources.ContainerResources{{Name: "main", Devices: devices}},
	}}}
	oldList := &runtimeapi.Container{Id: "old-instance", State: runtimeapi.ContainerState_CONTAINER_RUNNING}
	oldStatus := &runtimeapi.ContainerStatus{Id: "old-instance", State: runtimeapi.ContainerState_CONTAINER_RUNNING,
		Mounts: []*runtimeapi.Mount{{HostPath: lease.Config()}}}
	cri := &independentCRI{
		containers: map[string][]*runtimeapi.Container{"old-uid": {oldList}, "new-uid": {{Id: "new-instance", State: runtimeapi.ContainerState_CONTAINER_RUNNING}}},
		statuses: map[string]*runtimeapi.ContainerStatus{
			"old-instance": oldStatus,
			"new-instance": {Id: "new-instance", State: runtimeapi.ContainerState_CONTAINER_RUNNING, Mounts: []*runtimeapi.Mount{{HostPath: filepath.Join(t.TempDir(), "new-generation", "config.json")}}},
		},
	}
	evidence := RuntimeEvidence{Pods: pods, Runtime: cri, Resources: resources, NodeName: "test-node"}

	podIdentity = "new-uid"
	binding, err := evidence.Binding(ctx, lease)
	if err != nil || binding != nil {
		t.Fatalf("same-name replacement claimed old lease: %+v, %v", binding, err)
	}
	podIdentity = "old-uid"
	binding, err = evidence.Binding(ctx, lease)
	if err != nil || binding == nil || binding.PodUID != "old-uid" {
		t.Fatalf("mount-backed binding not resolved: %+v, %v", binding, err)
	}
	lease.Binding = binding

	check := func(name string, want bool) {
		t.Helper()
		got, err := evidence.Ended(ctx, lease)
		if err != nil || got != want {
			t.Errorf("%s: Ended=%v, err=%v, want=%v", name, got, err, want)
		}
	}
	resources.pods = nil
	oldList.State = runtimeapi.ContainerState_CONTAINER_EXITED
	oldStatus.State = runtimeapi.ContainerState_CONTAINER_EXITED
	check("stopped process in an active Pod can restart", false)

	podIdentity = ""
	oldList.State = runtimeapi.ContainerState_CONTAINER_RUNNING
	check("force deleted Pod with live old runtime", false)
	oldList.State = runtimeapi.ContainerState_CONTAINER_EXITED
	oldStatus.State = runtimeapi.ContainerState_CONTAINER_RUNNING
	check("List shows exit but status does not", false)

	oldStatus.State = runtimeapi.ContainerState_CONTAINER_EXITED
	podIdentity = "new-uid"
	check("same-name replacement doesn't claim old lease", true)
	resources.pods = []*podresources.PodResources{{Name: "job", Namespace: "default",
		Containers: []*podresources.ContainerResources{{Name: "main", Devices: []*podresources.ContainerDevices{{ResourceName: lease.Resource, DeviceIds: []string{"mem-02"}}}}}}}
	check("PodResources still holds one original device ID", false)

	resources.pods = nil
	resources.err = errors.New("pending reconnect")
	if ended, err := evidence.Ended(ctx, lease); err == nil || ended {
		t.Errorf("unavailable kubelet yielded release: %v, %v", ended, err)
	}
}
