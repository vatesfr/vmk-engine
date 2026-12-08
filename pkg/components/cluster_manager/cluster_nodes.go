package cluster_manager

import (
	"context"
	"log/slog"

	"github.com/gofrs/uuid"
	"github.com/samber/lo"
	lop "github.com/samber/lo/parallel"

	"github.com/vatesfr/vmk-engine/pkg/strategies"

	"k8s.io/utils/ptr"
)

func (c ClusterManager) resolveNode(ctx context.Context, clusterID, nodeID uuid.UUID) (string, string, error) {
	if err := validateClusterUUID(clusterID); err != nil {
		return "", "", err
	}
	if nodeID == uuid.Nil {
		return "", "", strategies.ErrNodeIDRequired
	}
	cluster, err := c.clusterResources.GetByUUID(ctx, clusterID)
	if err != nil {
		return "", "", err
	}
	nodeName, err := c.clusterMachines.GetNodeName(ctx, clusterID, nodeID)
	return cluster.Name, nodeName, err
}

func (c ClusterManager) SetClusterNodeCordon(ctx context.Context, clusterID, nodeID uuid.UUID, cordoned bool) error {
	clusterName, nodeName, err := c.resolveNode(ctx, clusterID, nodeID)
	if err != nil {
		return err
	}
	if c.workloadResources == nil {
		return strategies.ErrWorkloadUnavailable
	}
	if err := c.workloadResources.SetCordon(ctx, clusterName, nodeName, cordoned); err != nil {
		return err
	}
	c.recordNodeState(ctx, clusterID, nodeID, strategies.WorkloadNodeState{IsCordon: &cordoned, IsDraining: ptr.To(false)})
	return nil
}

func (c ClusterManager) DrainClusterNode(ctx context.Context, clusterID, nodeID uuid.UUID, options strategies.DrainOptions) error {
	if options.Timeout < 0 || options.Timeout > strategies.MaxDrainTimeout {
		return strategies.ErrInvalidDrainOptions
	}
	clusterName, nodeName, err := c.resolveNode(ctx, clusterID, nodeID)
	if err != nil {
		return err
	}
	if c.workloadResources == nil {
		return strategies.ErrWorkloadUnavailable
	}
	c.recordNodeState(ctx, clusterID, nodeID, strategies.WorkloadNodeState{IsCordon: ptr.To(true), IsDraining: ptr.To(true)})
	err = c.workloadResources.Drain(ctx, clusterName, nodeName, options)
	// The drain cordons first, so a failure can happen before or after the
	// cordon: read the Node again. An unknown cordon keeps the recorded one.
	final := strategies.WorkloadNodeState{IsCordon: ptr.To(true), IsDraining: ptr.To(false)}
	if err != nil {
		states, _ := c.workloadResources.GetNodeStates(context.WithoutCancel(ctx), clusterName)
		final.IsCordon = states[nodeName].IsCordon
	}
	c.recordNodeState(ctx, clusterID, nodeID, final)
	return err
}

// recordNodeState stores the workload Node state on its Machine, so node
// events report it. The workload operation already happened: a failure here
// is only logged, and it must survive a client disconnection.
func (c ClusterManager) recordNodeState(ctx context.Context, clusterID, nodeID uuid.UUID, state strategies.WorkloadNodeState) {
	if err := c.clusterMachines.SetNodeState(context.WithoutCancel(ctx), clusterID, nodeID, state); err != nil {
		slog.ErrorContext(ctx, "record node state on Machine", "cluster", clusterID, "node", nodeID, "error", err)
	}
}

func (c ClusterManager) getNodeStates(ctx context.Context, clusterID uuid.UUID) map[string]strategies.WorkloadNodeState {
	cluster, err := c.clusterResources.GetByUUID(ctx, clusterID)
	if err != nil {
		return nil
	}
	states, _ := c.workloadResources.GetNodeStates(ctx, cluster.Name)
	return states
}

// Enrichment is best effort: management information remains available during outages.
func (c ClusterManager) enrichNodes(ctx context.Context, nodes []strategies.ClusterNodeInfo) {
	if c.workloadResources == nil {
		return
	}
	indicesByCluster := lo.GroupBy(lo.Range(len(nodes)), func(i int) uuid.UUID {
		return nodes[i].ParentCluster
	})
	lop.ForEach(lo.Values(indicesByCluster), func(indices []int, _ int) {
		// Each cluster owns distinct indices; no result map is shared between goroutines.
		// A partial result can still contain known cordon states after a pod-list failure.
		states := c.getNodeStates(ctx, nodes[indices[0]].ParentCluster)
		for _, i := range indices {
			// The workload state wins; the Machine annotations remain when it is unknown.
			state := states[nodes[i].NodeName]
			if state.IsCordon != nil {
				nodes[i].IsCordon = state.IsCordon
			}
			if state.IsDraining != nil {
				nodes[i].IsDraining = state.IsDraining
			}
		}
	})
}

// Node states and volumes write distinct fields, so both reads run concurrently.
func (c ClusterManager) enrichCluster(ctx context.Context, cluster *strategies.ClusterInfo) {
	lop.ForEach([]func(context.Context, *strategies.ClusterInfo){
		c.enrichClusterNodeStates, c.enrichClusterVolumes,
	}, func(enrich func(context.Context, *strategies.ClusterInfo), _ int) {
		enrich(ctx, cluster)
	})
}

func (c ClusterManager) enrichClusterNodeStates(ctx context.Context, cluster *strategies.ClusterInfo) {
	if c.workloadResources == nil {
		return
	}
	states, _ := c.workloadResources.GetNodeStates(ctx, cluster.Name)
	if len(states) == 0 {
		return
	}
	cordon, draining := make([]*bool, 0, len(states)), make([]*bool, 0, len(states))
	for _, state := range states {
		cordon = append(cordon, state.IsCordon)
		draining = append(draining, state.IsDraining)
	}
	// Missing Machine node references must not turn an unknown state into false.
	unknown := false
	if c.clusterMachines != nil {
		machines, err := c.clusterMachines.GetMachinesByCluster(ctx, cluster.ID)
		unknown = err != nil
		for _, machine := range machines {
			if _, found := states[machine.NodeName]; !found {
				unknown = true
			}
		}
	}
	cluster.IsCordon = aggregateState(cordon, unknown)
	cluster.IsDraining = aggregateState(draining, unknown)
}

func aggregateState(states []*bool, unknown bool) *bool {
	for _, state := range states {
		if state == nil {
			unknown = true
		} else if *state {
			value := true
			return &value
		}
	}
	if unknown {
		return nil
	}
	value := false
	return &value
}
