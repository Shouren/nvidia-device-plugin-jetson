package plugin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"
	api "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/nvidia-jetson-device-plugin/internal/node"
)

const containerRoot = "/run/jetson-gpumem"

type Options struct {
	Resource, KubeletSocket, PluginSocket, HookLibrary string
	Capacity                                           int
}

type allocator interface {
	Allocate(context.Context, node.Batch) ([]node.Lease, error)
	Check(context.Context, string, []string) error
}

type Service struct {
	api.UnimplementedDevicePluginServer
	options Options
	devices []*api.Device
	ids     map[string]bool
	node    allocator
}

func New(opt Options, manager allocator) (*Service, error) {
	domain, name, ok := strings.Cut(opt.Resource, "/")
	if !ok || !strings.Contains(domain, ".") || strings.HasSuffix(domain, "kubernetes.io") ||
		len(validation.IsDNS1123Subdomain(domain)) != 0 || len(validation.IsQualifiedName(name)) != 0 {
		return nil, fmt.Errorf("invalid extended resource name %q", opt.Resource)
	}
	if opt.Capacity <= 0 {
		return nil, errors.New("gpumem capacity must be positive")
	}
	if !filepath.IsAbs(opt.HookLibrary) {
		return nil, errors.New("hook-library must be an absolute host path")
	}
	p := &Service{options: opt, node: manager, ids: make(map[string]bool, opt.Capacity)}
	for n := 1; n <= opt.Capacity; n++ {
		id := fmt.Sprintf("mem-%06d", n)
		p.devices = append(p.devices, &api.Device{ID: id, Health: api.Healthy})
		p.ids[id] = true
	}
	return p, nil
}

func (p *Service) GetDevicePluginOptions(context.Context, *api.Empty) (*api.DevicePluginOptions, error) {
	return &api.DevicePluginOptions{PreStartRequired: true}, nil
}

func (p *Service) ListAndWatch(_ *api.Empty, stream api.DevicePlugin_ListAndWatchServer) error {
	if err := stream.Send(&api.ListAndWatchResponse{Devices: p.devices}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return nil
}

func (p *Service) validate(ids []string, seen map[string]bool) error {
	if len(ids) == 0 {
		return status.Error(codes.InvalidArgument, "empty device list")
	}
	for _, id := range ids {
		if !p.ids[id] || seen[id] {
			return status.Errorf(codes.InvalidArgument, "invalid or duplicate device ID %q", id)
		}
		seen[id] = true
	}
	return nil
}

func (p *Service) Allocate(ctx context.Context, req *api.AllocateRequest) (*api.AllocateResponse, error) {
	batch := node.Batch{Resource: p.options.Resource}
	seen := make(map[string]bool)
	for _, input := range req.ContainerRequests {
		if err := p.validate(input.GetDevicesIDs(), seen); err != nil {
			return nil, err
		}
		batch.Requests = append(batch.Requests, input.DevicesIDs)
	}
	if len(batch.Requests) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty allocation")
	}
	leases, err := p.node.Allocate(ctx, batch)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if len(leases) != len(batch.Requests) {
		return nil, status.Error(codes.Internal, "node manager returned an incomplete allocation")
	}
	response := &api.AllocateResponse{}
	for _, lease := range leases {
		response.ContainerResponses = append(response.ContainerResponses, p.containerResponse(lease))
	}
	return response, nil
}

func (p *Service) containerResponse(lease node.Lease) *api.ContainerAllocateResponse {
	mount := func(host, name string, readonly bool) *api.Mount {
		return &api.Mount{HostPath: host, ContainerPath: filepath.Join(containerRoot, name), ReadOnly: readonly}
	}
	return &api.ContainerAllocateResponse{
		Envs: map[string]string{
			"CUDA_MPS_PIPE_DIRECTORY": containerRoot + "/pipe",
			"LD_PRELOAD":              containerRoot + "/hook.so",
			"JETSON_CUDA_QUOTA_FILE":  containerRoot + "/ledger",
			"JETSON_MPS_LIMIT_MIB":    strconv.Itoa(lease.LimitMiB),
			"JETSON_LEASE_GENERATION": lease.Generation,
		},
		Mounts: []*api.Mount{
			mount(p.options.HookLibrary, "hook.so", true),
			mount(lease.Pipe, "pipe", true),
			mount(lease.Config(), "config.json", true),
			mount(lease.Ledger(), "ledger", false),
		},
	}
}

func (p *Service) PreStartContainer(ctx context.Context, req *api.PreStartContainerRequest) (*api.PreStartContainerResponse, error) {
	if err := p.validate(req.DevicesIDs, make(map[string]bool)); err != nil {
		return nil, err
	}
	if err := p.node.Check(ctx, p.options.Resource, req.DevicesIDs); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &api.PreStartContainerResponse{}, nil
}

func (p *Service) Serve(ctx context.Context) error {
	var previous os.FileInfo
	var server *grpc.Server
	var failure chan error
	stop := func() {
		if server != nil {
			server.Stop()
			server = nil
		}
	}
	defer stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	registered := false
	for {
		info, err := os.Stat(p.options.KubeletSocket)
		if err == nil {
			_, endpointErr := os.Lstat(p.options.PluginSocket)
			if !registered || previous == nil || !os.SameFile(info, previous) || errors.Is(endpointErr, os.ErrNotExist) {
				if server == nil || errors.Is(endpointErr, os.ErrNotExist) {
					stop()
					listener, err := node.ListenUnix(p.options.PluginSocket, 0660)
					if err != nil {
						return err
					}
					server = grpc.NewServer()
					api.RegisterDevicePluginServer(server, p)
					failure = make(chan error, 1)
					go func(server *grpc.Server, listener net.Listener, failures chan<- error) {
						failures <- server.Serve(listener)
					}(server, listener, failure)
				}
				if err := p.register(ctx); err != nil {
					log.Printf("register device plugin: %v", err)
					registered = false
				} else {
					registered, previous = true, info
				}
			}
		} else {
			registered = false
		}

		select {
		case <-ctx.Done():
			return nil
		case err := <-failure:
			return err
		case <-tick.C:
		}
	}
}

func (p *Service) register(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "unix://"+p.options.KubeletSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock())
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = api.NewRegistrationClient(conn).Register(ctx, &api.RegisterRequest{
		Version: api.Version, Endpoint: filepath.Base(p.options.PluginSocket),
		ResourceName: p.options.Resource, Options: &api.DevicePluginOptions{PreStartRequired: true},
	})
	return err
}
