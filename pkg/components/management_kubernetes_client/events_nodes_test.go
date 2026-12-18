package management_kubernetes_client

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

type fakeWorkloadNodes struct {
	cordons map[string]*bool
	calls   []string
	handle  func(strategies.WorkloadNodeChange)
	stopped bool
}

func (f *fakeWorkloadNodes) WatchCluster(clusterName string) {
	f.calls = append(f.calls, "watch "+clusterName)
}

func (f *fakeWorkloadNodes) ForgetCluster(clusterName string) {
	f.calls = append(f.calls, "forget "+clusterName)
}

func (f *fakeWorkloadNodes) IsCordon(clusterName, nodeName string) *bool {
	return f.cordons[clusterName+"/"+nodeName]
}

func (f *fakeWorkloadNodes) ObserveNodes(_ context.Context, handle func(strategies.WorkloadNodeChange)) func() {
	f.handle = handle
	return func() { f.stopped = true }
}

func registeredMachine(name, cluster, nodeName string) *capiv1.Machine {
	machine := machineWithStatus(name, testNamespace, cluster, false, "")
	machine.UID = types.UID("uid-" + name)
	machine.Status.NodeRef = capiv1.MachineNodeReference{Name: nodeName}
	return machine
}

func TestNodeEventsCarryWorkloadCordon(t *testing.T) {
	cordoned := registeredMachine("cordoned", clusterName, "worker-1")
	other := registeredMachine("other", clusterName, "worker-2")
	elsewhere := registeredMachine("elsewhere", otherClusterName, "worker-1")
	informerCache := newEventCache(t, cordoned, other, elsewhere)
	nodes := &fakeWorkloadNodes{cordons: map[string]*bool{clusterName + "/worker-1": ptr.To(true)}}
	var changes []strategies.KubernetesResourceChange
	stop, err := NewEventClient(informerCache, testNamespace, nodes).ObserveKubernetesResources(t.Context(), func(change strategies.KubernetesResourceChange) {
		changes = append(changes, change)
	})
	require.NoError(t, err)

	updated := cordoned.DeepCopy()
	updated.Status.Addresses = capiv1.MachineAddresses{{Type: capiv1.MachineInternalIP, Address: workerIP}}
	informerCache.machines.handler.OnUpdate(cordoned, updated)
	require.Len(t, changes, 1)
	assert.Equal(t, ptr.To(true), changes[0].Previous.Node.IsCordon, "a Machine change keeps the cordon state")
	assert.Equal(t, ptr.To(true), changes[0].Current.Node.IsCordon)

	require.NotNil(t, nodes.handle)
	nodes.handle(strategies.WorkloadNodeChange{ClusterName: clusterName, NodeName: "worker-1", WasCordon: ptr.To(true), IsCordon: ptr.To(false)})
	require.Len(t, changes, 2, "only the Machine of this Node in this cluster changes")
	assert.Equal(t, "cordoned", changes[1].Current.Name)
	assert.Equal(t, ptr.To(true), changes[1].Previous.Node.IsCordon)
	assert.Equal(t, ptr.To(false), changes[1].Current.Node.IsCordon)

	nodes.handle(strategies.WorkloadNodeChange{ClusterName: clusterName, NodeName: "unregistered", IsCordon: ptr.To(false)})
	assert.Len(t, changes, 2, "a Node without Machine produces no event")

	stop()
	assert.True(t, nodes.stopped)
}

func TestNodeWatchFollowsKubeconfigAvailability(t *testing.T) {
	informerCache := newEventCache(t)
	nodes := &fakeWorkloadNodes{}
	stop, err := NewEventClient(informerCache, testNamespace, nodes).ObserveKubernetesResources(t.Context(), func(strategies.KubernetesResourceChange) {})
	require.NoError(t, err)
	defer stop()
	cluster := &capiv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: testNamespace, UID: eventResourceUID}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-kubeconfig", Namespace: testNamespace},
		Data:       map[string][]byte{kubeconfigKey: []byte(secretExampleValue)},
	}
	informerCache.clusters.handler.OnAdd(cluster, true)
	informerCache.secrets.handler.OnAdd(secret, true)
	assert.Equal(t, []string{"forget " + clusterName, "watch " + clusterName}, nodes.calls, "the initial list starts the watch")

	rotated := secret.DeepCopy()
	rotated.Data[kubeconfigKey] = []byte("rotated")
	informerCache.secrets.handler.OnUpdate(secret, rotated)
	assert.Equal(t, "watch "+clusterName, nodes.calls[len(nodes.calls)-1], "a rotated kubeconfig is passed on")

	informerCache.secrets.handler.OnDelete(rotated)
	assert.Equal(t, "forget "+clusterName, nodes.calls[len(nodes.calls)-1])
	informerCache.secrets.handler.OnAdd(secret, false)
	informerCache.clusters.handler.OnDelete(cluster)
	assert.Equal(t, "forget "+clusterName, nodes.calls[len(nodes.calls)-1], "a deleted Cluster stops its watch")
}
