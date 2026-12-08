package strategies

import "context"

// ForWatchingWorkloadNodes keeps a Node watch per workload cluster. CAPI
// Machines do not report whether their Node is cordoned, so node events read
// it from these watches.
type ForWatchingWorkloadNodes interface {
	// WatchCluster starts the Node watch of a cluster with its current
	// kubeconfig, or restarts it when the kubeconfig changed. It does not block.
	WatchCluster(clusterName string)
	// ForgetCluster stops the Node watch of a cluster.
	ForgetCluster(clusterName string)
	// IsCordon returns nil until the cluster's Nodes are listed, or when the
	// Node is unknown.
	IsCordon(clusterName, nodeName string) *bool
	// ObserveNodes reports cordon changes after the initial list of each
	// cluster, until ctx is canceled or stop is called.
	ObserveNodes(ctx context.Context, handle func(WorkloadNodeChange)) (stop func())
}

type WorkloadNodeChange struct {
	ClusterName string
	NodeName    string
	WasCordon   *bool
	IsCordon    *bool
}
