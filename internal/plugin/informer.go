package plugin

import (
	"context"
	"log"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Project-HAMi/nvidia-jetson-device-plugin/internal/node"
)

func ObservePods(ctx context.Context, client coreclient.PodsGetter, nodeName, resource string, notify func(context.Context, node.PodSignal) error) error {
	pods := client.Pods(metav1.NamespaceAll)
	field := fields.OneTermEqualSelector("spec.nodeName", nodeName).String()
	source := &cache.ListWatch{
		ListFunc: func(opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = field
			return pods.List(ctx, opts)
		},
		WatchFunc: func(opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = field
			return pods.Watch(ctx, opts)
		},
	}
	informer := cache.NewSharedIndexInformer(source, &corev1.Pod{}, time.Minute, cache.Indexers{})
	signal := func(obj any, deleted bool) {
		if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = tombstone.Obj
		}
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod.Spec.NodeName != nodeName || !hasResource(pod, resource) {
			return
		}
		timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		observation := node.PodSignal{
			PodUID: string(pod.UID), Namespace: pod.Namespace, Name: pod.Name, Deleted: deleted,
			Terminating: pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded ||
				pod.Status.Phase == corev1.PodFailed,
		}
		if err := notify(timeout, observation); err != nil && ctx.Err() == nil {
			log.Printf("notify node manager of pod %s: %v", pod.UID, err)
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { signal(obj, false) },
		UpdateFunc: func(_, current any) { signal(current, false) },
		DeleteFunc: func(obj any) { signal(obj, true) },
	})
	if err != nil {
		return err
	}
	go informer.Run(ctx.Done())
	return nil
}

func hasResource(pod *corev1.Pod, resource string) bool {
	for _, container := range pod.Spec.Containers {
		limits := container.Resources.Limits[corev1.ResourceName(resource)]
		requests := container.Resources.Requests[corev1.ResourceName(resource)]
		if limits.Sign() > 0 || requests.Sign() > 0 {
			return true
		}
	}
	return false
}
