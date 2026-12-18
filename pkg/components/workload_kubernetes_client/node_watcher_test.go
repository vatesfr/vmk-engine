package workload_kubernetes_client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

const (
	watchedCluster = "watched"
	watchedNode    = "worker-1"
	addedNode      = "worker-3"
	firstConfig    = "first kubeconfig"
	rotatedConfig  = "rotated kubeconfig"
	eventTimeout   = 5 * time.Second
)

type kubeconfigs struct {
	mu     sync.Mutex
	values map[string]string
}

func (k *kubeconfigs) Get(_ context.Context, clusterName string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	value, found := k.values[clusterName]
	if !found {
		return "", strategies.ErrClusterNotFound
	}
	return value, nil
}

func (k *kubeconfigs) set(clusterName, value string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values[clusterName] = value
}

type watchFixture struct {
	watcher *NodeWatcher
	configs *kubeconfigs
	clients map[string]*fake.Clientset
	changes chan strategies.WorkloadNodeChange
	stop    func()
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	f := &watchFixture{
		configs: &kubeconfigs{values: map[string]string{watchedCluster: firstConfig}},
		clients: map[string]*fake.Clientset{},
		changes: make(chan strategies.WorkloadNodeChange, 16),
	}
	for _, config := range []string{firstConfig, rotatedConfig} {
		f.clients[config] = fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: watchedNode}})
	}
	f.watcher = NewNodeWatcher(t.Context(), f.configs)
	f.watcher.newClient = func(kubeconfig string) (kubernetes.Interface, error) { return f.clients[kubeconfig], nil }
	f.stop = f.watcher.ObserveNodes(t.Context(), func(change strategies.WorkloadNodeChange) { f.changes <- change })
	return f
}

func (f *watchFixture) setCordon(t *testing.T, kubeconfig string, cordoned bool) {
	t.Helper()
	nodes := f.clients[kubeconfig].CoreV1().Nodes()
	node, err := nodes.Get(t.Context(), watchedNode, metav1.GetOptions{})
	require.NoError(t, err)
	node.Spec.Unschedulable = cordoned
	_, err = nodes.Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func (f *watchFixture) waitCordon(t *testing.T, want *bool) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, want, f.watcher.IsCordon(watchedCluster, watchedNode))
	}, eventTimeout, 10*time.Millisecond)
}

func (f *watchFixture) nextChange(t *testing.T) strategies.WorkloadNodeChange {
	t.Helper()
	select {
	case change := <-f.changes:
		return change
	case <-time.After(eventTimeout):
		t.Fatal("no Node change reported")
		return strategies.WorkloadNodeChange{}
	}
}

func (f *watchFixture) noChange(t *testing.T) {
	t.Helper()
	select {
	case change := <-f.changes:
		t.Fatalf("unexpected Node change: %+v", change)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestNodeWatcherReportsCordonChanges(t *testing.T) {
	f := newWatchFixture(t)
	assert.Nil(t, f.watcher.IsCordon(watchedCluster, watchedNode), "unknown before the cluster is watched")
	f.watcher.WatchCluster(watchedCluster)
	f.waitCordon(t, ptr.To(false))
	f.noChange(t)

	f.setCordon(t, firstConfig, true)
	assert.Equal(t, strategies.WorkloadNodeChange{
		ClusterName: watchedCluster, NodeName: watchedNode, WasCordon: ptr.To(false), IsCordon: ptr.To(true),
	}, f.nextChange(t))
	assert.Equal(t, ptr.To(true), f.watcher.IsCordon(watchedCluster, watchedNode))
	assert.Nil(t, f.watcher.IsCordon(watchedCluster, "unknown-node"))

	nodes := f.clients[firstConfig].CoreV1().Nodes()
	node, err := nodes.Get(t.Context(), watchedNode, metav1.GetOptions{})
	require.NoError(t, err)
	node.Labels = map[string]string{"team": "platform"}
	_, err = nodes.Update(t.Context(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.noChange(t)

	_, err = nodes.Create(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: addedNode}}, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, strategies.WorkloadNodeChange{ClusterName: watchedCluster, NodeName: addedNode, IsCordon: ptr.To(false)}, f.nextChange(t))

	require.NoError(t, nodes.Delete(t.Context(), watchedNode, metav1.DeleteOptions{}))
	assert.Equal(t, strategies.WorkloadNodeChange{ClusterName: watchedCluster, NodeName: watchedNode, WasCordon: ptr.To(true)}, f.nextChange(t))
	f.waitCordon(t, nil)
}

func TestNodeWatcherFollowsKubeconfigLifecycle(t *testing.T) {
	f := newWatchFixture(t)
	f.watcher.WatchCluster(watchedCluster)
	f.waitCordon(t, ptr.To(false))
	first := f.watcher.clusters[watchedCluster]
	f.watcher.WatchCluster(watchedCluster)
	assert.Same(t, first, f.watcher.clusters[watchedCluster], "an unchanged kubeconfig keeps the watch")

	require.NoError(t, f.clients[rotatedConfig].Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: watchedNode}, Spec: corev1.NodeSpec{Unschedulable: true}}, ""))
	f.configs.set(watchedCluster, rotatedConfig)
	f.watcher.WatchCluster(watchedCluster)
	f.waitCordon(t, ptr.To(true))
	f.setCordon(t, firstConfig, true)
	f.noChange(t)

	f.watcher.ForgetCluster(watchedCluster)
	assert.Nil(t, f.watcher.IsCordon(watchedCluster, watchedNode))
	f.setCordon(t, rotatedConfig, false)
	f.noChange(t)
}

func TestNodeWatcherStopsObserving(t *testing.T) {
	f := newWatchFixture(t)
	f.watcher.WatchCluster(watchedCluster)
	f.waitCordon(t, ptr.To(false))
	f.stop()
	f.setCordon(t, firstConfig, true)
	f.waitCordon(t, ptr.To(true))
	f.noChange(t)

	f.watcher.WatchCluster("unreadable")
	assert.Nil(t, f.watcher.IsCordon("unreadable", watchedNode), "an unreadable kubeconfig starts no watch")
}

type versionedInformer struct {
	toolscache.SharedIndexInformer
	version string
}

func (i *versionedInformer) LastSyncResourceVersion() string { return i.version }

func TestWatchErrorsWarnOncePerOutage(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	levels := func() []string {
		var result []string
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if line != "" {
				result = append(result, strings.Fields(line)[1])
			}
		}
		logs.Reset()
		return result
	}
	informer := &versionedInformer{version: "10"}
	logError := watchErrorLogger(watchedCluster, informer)
	unreachable := errors.New("connection refused")

	logError(t.Context(), nil, unreachable)
	logError(t.Context(), nil, unreachable)
	logError(t.Context(), nil, unreachable)
	assert.Equal(t, []string{"level=WARN", "level=DEBUG", "level=DEBUG"}, levels(), "retries during an outage are debug")

	logError(t.Context(), nil, io.EOF)
	logError(t.Context(), nil, apierrors.NewResourceExpired("too old"))
	assert.Empty(t, levels(), "normal watch ends are not errors")

	informer.version = "11"
	logError(t.Context(), nil, unreachable)
	assert.Equal(t, []string{"level=WARN"}, levels(), "a new outage after a sync warns again")
}
