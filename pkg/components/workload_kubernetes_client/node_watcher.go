package workload_kubernetes_client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

// NodeWatcher keeps one Node informer per workload cluster. Informers keep
// only what node events need, and stop with the watcher's context.
type NodeWatcher struct {
	ctx       context.Context
	configs   strategies.ForGettingClusterConfig
	newClient func(kubeconfig string) (kubernetes.Interface, error)

	mu        sync.Mutex
	clusters  map[string]*clusterNodes
	observers map[int]func(strategies.WorkloadNodeChange)
	nextID    int
}

type clusterNodes struct {
	kubeconfig string
	informer   toolscache.SharedIndexInformer
	cancel     context.CancelFunc
}

var _ strategies.ForWatchingWorkloadNodes = (*NodeWatcher)(nil)

func NewNodeWatcher(ctx context.Context, configs strategies.ForGettingClusterConfig) *NodeWatcher {
	return &NodeWatcher{
		ctx: ctx, configs: configs, newClient: newWatchClient,
		clusters:  make(map[string]*clusterNodes),
		observers: make(map[int]func(strategies.WorkloadNodeChange)),
	}
}

// newWatchClient has no request timeout: it would end every watch.
func newWatchClient(kubeconfig string) (kubernetes.Interface, error) {
	config, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfig))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid kubeconfig", strategies.ErrWorkloadUnavailable)
	}
	return kubernetes.NewForConfig(config)
}

func (w *NodeWatcher) WatchCluster(clusterName string) {
	kubeconfig, err := w.configs.Get(w.ctx, clusterName)
	if err != nil {
		slog.WarnContext(w.ctx, "read workload kubeconfig for Node watch", "cluster", clusterName, "error", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if current, exists := w.clusters[clusterName]; exists {
		if current.kubeconfig == kubeconfig {
			return
		}
		current.cancel()
		delete(w.clusters, clusterName)
	}
	client, err := w.newClient(kubeconfig)
	if err != nil {
		slog.WarnContext(w.ctx, "create workload client for Node watch", "cluster", clusterName, "error", err)
		return
	}
	ctx, cancel := context.WithCancel(w.ctx)
	entry := &clusterNodes{
		kubeconfig: kubeconfig, cancel: cancel,
		informer: informers.NewSharedInformerFactory(client, 0).Core().V1().Nodes().Informer(),
	}
	if err := w.configure(clusterName, entry); err != nil {
		cancel()
		slog.WarnContext(w.ctx, "configure workload Node watch", "cluster", clusterName, "error", err)
		return
	}
	w.clusters[clusterName] = entry
	go entry.informer.Run(ctx.Done())
}

func (w *NodeWatcher) configure(clusterName string, entry *clusterNodes) error {
	// Keep only the fields node events read: the cache stays small on large clusters.
	if err := entry.informer.SetTransform(func(obj any) (any, error) {
		node, ok := obj.(*corev1.Node)
		if !ok {
			return obj, nil
		}
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: node.Name, UID: node.UID, ResourceVersion: node.ResourceVersion},
			Spec:       corev1.NodeSpec{Unschedulable: node.Spec.Unschedulable},
		}, nil
	}); err != nil {
		return err
	}
	if err := entry.informer.SetWatchErrorHandlerWithContext(watchErrorLogger(clusterName, entry.informer)); err != nil {
		return err
	}
	_, err := entry.informer.AddEventHandler(toolscache.ResourceEventHandlerDetailedFuncs{
		// The initial list only seeds the cache: REST reads already report these states.
		AddFunc: func(obj any, initial bool) {
			if !initial {
				w.notify(entry, clusterName, nil, obj)
			}
		},
		UpdateFunc: func(oldObj, newObj any) { w.notify(entry, clusterName, oldObj, newObj) },
		DeleteFunc: func(obj any) { w.notify(entry, clusterName, obj, nil) },
	})
	return err
}

// watchErrorLogger warns once per outage: the reflector retries with backoff,
// so an unreachable cluster would otherwise log every few seconds. An outage
// ends when the informer has synced again since the last error. The reflector
// calls the handler from a single goroutine.
func watchErrorLogger(clusterName string, informer toolscache.SharedIndexInformer) func(context.Context, *toolscache.Reflector, error) {
	failing, failedAt := false, ""
	return func(ctx context.Context, _ *toolscache.Reflector, err error) {
		// Like client-go, ignore watches that close normally or expire.
		if errors.Is(err, io.EOF) || apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
			return
		}
		version := informer.LastSyncResourceVersion()
		if failing && version == failedAt {
			slog.DebugContext(ctx, "watch workload Nodes", "cluster", clusterName, "error", err)
			return
		}
		failing, failedAt = true, version
		slog.WarnContext(ctx, "watch workload Nodes; retrying", "cluster", clusterName, "error", err)
	}
}

func nodeCordon(obj any) (string, *bool) {
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	node, ok := obj.(*corev1.Node)
	if !ok {
		return "", nil
	}
	return node.Name, &node.Spec.Unschedulable
}

func (w *NodeWatcher) notify(entry *clusterNodes, clusterName string, before, after any) {
	beforeName, wasCordon := nodeCordon(before)
	afterName, isCordon := nodeCordon(after)
	name := afterName
	if name == "" {
		name = beforeName
	}
	if name == "" || (wasCordon != nil && isCordon != nil && *wasCordon == *isCordon) {
		return
	}
	w.mu.Lock()
	// A replaced informer may still deliver a few callbacks after its cancellation.
	if w.clusters[clusterName] != entry {
		w.mu.Unlock()
		return
	}
	observers := make([]func(strategies.WorkloadNodeChange), 0, len(w.observers))
	for _, observer := range w.observers {
		observers = append(observers, observer)
	}
	w.mu.Unlock()
	// Observers read IsCordon, so they run without the lock.
	change := strategies.WorkloadNodeChange{ClusterName: clusterName, NodeName: name, WasCordon: wasCordon, IsCordon: isCordon}
	for _, observer := range observers {
		observer(change)
	}
}

func (w *NodeWatcher) ForgetCluster(clusterName string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if current, exists := w.clusters[clusterName]; exists {
		current.cancel()
		delete(w.clusters, clusterName)
	}
}

func (w *NodeWatcher) IsCordon(clusterName, nodeName string) *bool {
	w.mu.Lock()
	entry, exists := w.clusters[clusterName]
	w.mu.Unlock()
	if !exists || nodeName == "" || !entry.informer.HasSynced() {
		return nil
	}
	obj, found, err := entry.informer.GetStore().GetByKey(nodeName)
	if err != nil || !found {
		return nil
	}
	_, cordon := nodeCordon(obj)
	return cordon
}

func (w *NodeWatcher) ObserveNodes(ctx context.Context, handle func(strategies.WorkloadNodeChange)) func() {
	w.mu.Lock()
	id := w.nextID
	w.nextID++
	w.observers[id] = handle
	w.mu.Unlock()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			w.mu.Lock()
			delete(w.observers, id)
			w.mu.Unlock()
		})
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	return stop
}
