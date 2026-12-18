package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"

	"github.com/Project-HAMi/nvidia-jetson-device-plugin/internal/node"
	"github.com/Project-HAMi/nvidia-jetson-device-plugin/internal/plugin"
)

const managerSocket = "/run/jetson-gpumem/manager.sock"
const hookLibrary = "/opt/jetson-gpumem/libcuda-quota.so"
const stateDir = "/var/lib/jetson-mps"
const bundledHook = "/usr/local/lib/jetson-gpumem/libcuda-quota.so"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: jetson-gpumem <plugin|manager|install-hook> [flags]")
	}
	name := args[0]
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	socket := flags.String("manager-socket", managerSocket, "Node manager Unix socket")
	library := flags.String("hook-library", hookLibrary, "Absolute host path of the CUDA Hook library")
	nodeName := flags.String("node-name", os.Getenv("NODE_NAME"), "Kubernetes node name")
	kubeconfig := flags.String("kubeconfig", "", "Kubeconfig path, or use the in-cluster credentials")
	switch name {
	case "install-hook":
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		source := flags.String("source", bundledHook, "Bundled arm64 CUDA Hook")
		destination := flags.String("hook-library", hookLibrary, "Absolute host path of the installed Hook")
		state := flags.String("state-dir", stateDir, "Manager lease state directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("install-hook does not accept positional arguments")
		}
		return node.InstallHook(*source, *destination, *state)
	case "plugin":
		options := plugin.Options{}
		flags.StringVar(&options.Resource, "resource-name", "jetson.nvidia.com/gpumem", "Kubernetes extended resource")
		flags.IntVar(&options.Capacity, "gpumem-capacity-mib", 0, "Node GPU memory budget in MiB")
		flags.StringVar(&options.KubeletSocket, "kubelet-socket", "/var/lib/kubelet/device-plugins/kubelet.sock", "Kubelet registration socket")
		flags.StringVar(&options.PluginSocket, "plugin-socket", "/var/lib/kubelet/device-plugins/jetson-gpumem.sock", "Plugin service socket")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		options.HookLibrary = *library
		manager := node.NewClient(*socket)
		service, err := plugin.New(options, manager)
		if err != nil {
			return err
		}
		client, err := kubeClient(*nodeName, *kubeconfig)
		if err != nil {
			return err
		}
		if err := plugin.ObservePods(ctx, client, *nodeName, options.Resource, manager.Signal); err != nil {
			return err
		}
		return service.Serve(ctx)
	case "manager":
		options := node.Options{}
		flags.StringVar(&options.StateDir, "state-dir", stateDir, "Lease journal and ledger directory")
		flags.StringVar(&options.PipeRoot, "mps-pipe-root", "/run/jetson-mps", "MPS pipe root")
		flags.StringVar(&options.LogRoot, "mps-log-root", "/var/log/jetson-mps", "MPS log root")
		flags.IntVar(&options.UID, "mps-uid", 1000, "MPS host UID")
		flags.IntVar(&options.GID, "mps-gid", 1000, "MPS host GID")
		flags.IntVar(&options.MaxServers, "mps-max-servers", 0, "Maximum simultaneous MPS instances, or zero")
		flags.DurationVar(&options.HeartbeatTimeout, "heartbeat-timeout", node.DefaultHeartbeatTimeout, "Elapsed time before verifying a stale Hook heartbeat")
		control := flags.String("mps-control", "/usr/bin/nvidia-cuda-mps-control", "MPS control binary")
		criSocket := flags.String("cri-socket", "/run/containerd/containerd.sock", "containerd CRI socket")
		resourcesSocket := flags.String("pod-resources-socket", "/var/lib/kubelet/pod-resources/kubelet.sock", "Kubelet PodResources socket")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if options.UID < 0 || options.GID < 0 || options.MaxServers < 0 {
			return errors.New("MPS UID, GID and max servers must be nonnegative")
		}
		lock, err := node.LockState(options.StateDir)
		if err != nil {
			return err
		}
		defer lock.Close()
		options.HookLibrary = *library
		if _, err := os.Stat(options.HookLibrary); err != nil {
			return fmt.Errorf("load Hook library: %w", err)
		}
		client, err := kubeClient(*nodeName, *kubeconfig)
		if err != nil {
			return err
		}
		mps := node.Control{Binary: *control, UID: options.UID, GID: options.GID}
		if err := mps.Validate(); err != nil {
			return err
		}
		runtime, err := dial(ctx, *criSocket)
		if err != nil {
			return fmt.Errorf("connect to containerd CRI socket %s: %w", *criSocket, err)
		}
		defer runtime.Close()
		resources, err := dial(ctx, *resourcesSocket)
		if err != nil {
			return fmt.Errorf("connect to Kubelet PodResources socket %s: %w", *resourcesSocket, err)
		}
		defer resources.Close()
		listener, err := node.ListenUnix(*socket, 0600)
		if err != nil {
			return err
		}
		defer listener.Close()
		manager, err := node.Open(options, mps)
		if err != nil {
			return err
		}
		evidence := node.RuntimeEvidence{Pods: client, NodeName: *nodeName,
			Runtime:   runtimeapi.NewRuntimeServiceClient(runtime),
			Resources: podresources.NewPodResourcesListerClient(resources),
		}
		return manager.Serve(ctx, listener, evidence)
	default:
		return fmt.Errorf("unknown command %q", name)
	}
}

func kubeClient(nodeName, path string) (*coreclient.CoreV1Client, error) {
	if nodeName == "" {
		return nil, errors.New("--node-name is required")
	}
	var config *rest.Config
	var err error
	if path == "" {
		config, err = rest.InClusterConfig()
	} else {
		config, err = clientcmd.BuildConfigFromFlags("", path)
	}
	if err != nil {
		return nil, err
	}
	return coreclient.NewForConfig(config)
}

func dial(ctx context.Context, socket string) (*grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return grpc.DialContext(ctx, "unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithBlock(), grpc.WithReturnConnectionError())
}
