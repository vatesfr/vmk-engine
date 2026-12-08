package cluster_manager_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/vatesfr/vmk-engine/pkg/components/cluster_manager"
	uuids "github.com/vatesfr/vmk-engine/pkg/helpers/uuids"
	"github.com/vatesfr/vmk-engine/pkg/strategies"
	"github.com/vatesfr/vmk-engine/pkg/strategies/mocks"

	"k8s.io/utils/ptr"
)

var errOffline = errors.New("offline")

const (
	cordonAction      = "cordon"
	nodeActionCluster = "cluster"
)

func nodeState(cordon, draining *bool) strategies.WorkloadNodeState {
	return strategies.WorkloadNodeState{IsCordon: cordon, IsDraining: draining}
}

// The recorded states are written in order, even once the request is canceled.
func expectNodeStates(t *testing.T, machines *mocks.MockForManagingClusterMachines, states ...strategies.WorkloadNodeState) {
	var calls []any
	for _, state := range states {
		calls = append(calls, machines.EXPECT().SetNodeState(gomock.Any(), clusterUUID, deleteNodeUUID, state).DoAndReturn(
			func(ctx context.Context, _, _ uuid.UUID, _ strategies.WorkloadNodeState) error {
				require.NoError(t, ctx.Err())
				return nil
			}))
	}
	gomock.InOrder(calls...)
}

func TestNodeOperationsRecordTheNodeStateOnTheMachine(t *testing.T) {
	for _, action := range []string{cordonAction, "uncordon", "drain"} {
		t.Run(action, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := mocks.NewMockForManagingClusterResources(ctrl)
			machines := mocks.NewMockForManagingClusterMachines(ctrl)
			workload := mocks.NewMockForManagingWorkloadResources(ctrl)
			resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil)
			machines.EXPECT().GetNodeName(gomock.Any(), clusterUUID, deleteNodeUUID).Return(deleteNodeName, nil)
			manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, workload)
			ctx, cancel := context.WithCancel(t.Context())
			if action == "drain" {
				options := strategies.DrainOptions{Timeout: time.Minute, IgnoreDaemonSets: true}
				expectNodeStates(t, machines, nodeState(ptr.To(true), ptr.To(true)), nodeState(ptr.To(true), ptr.To(false)))
				workload.EXPECT().Drain(gomock.Any(), nodeActionCluster, deleteNodeName, options).DoAndReturn(
					func(context.Context, string, string, strategies.DrainOptions) error { cancel(); return nil })
				require.NoError(t, manager.DrainClusterNode(ctx, clusterUUID, deleteNodeUUID, options))
			} else {
				cordoned := action == cordonAction
				expectNodeStates(t, machines, nodeState(ptr.To(cordoned), ptr.To(false)))
				workload.EXPECT().SetCordon(gomock.Any(), nodeActionCluster, deleteNodeName, cordoned).DoAndReturn(
					func(context.Context, string, string, bool) error { cancel(); return nil })
				require.NoError(t, manager.SetClusterNodeCordon(ctx, clusterUUID, deleteNodeUUID, cordoned))
			}
		})
	}
}

func TestFailedDrainRecordsTheCordonReadAfterwards(t *testing.T) {
	for _, tc := range []struct {
		name       string
		states     map[string]strategies.WorkloadNodeState
		readErr    error
		wantCordon *bool
	}{
		{"cordoned", map[string]strategies.WorkloadNodeState{deleteNodeName: nodeState(ptr.To(true), nil)}, nil, ptr.To(true)},
		{"not cordoned", map[string]strategies.WorkloadNodeState{deleteNodeName: nodeState(ptr.To(false), ptr.To(false))}, nil, ptr.To(false)},
		{"unreachable", nil, errOffline, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := mocks.NewMockForManagingClusterResources(ctrl)
			machines := mocks.NewMockForManagingClusterMachines(ctrl)
			workload := mocks.NewMockForManagingWorkloadResources(ctrl)
			resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil)
			machines.EXPECT().GetNodeName(gomock.Any(), clusterUUID, deleteNodeUUID).Return(deleteNodeName, nil)
			expectNodeStates(t, machines, nodeState(ptr.To(true), ptr.To(true)), nodeState(tc.wantCordon, ptr.To(false)))
			workload.EXPECT().Drain(gomock.Any(), nodeActionCluster, deleteNodeName, gomock.Any()).Return(strategies.ErrDrainTimeout)
			workload.EXPECT().GetNodeStates(gomock.Any(), nodeActionCluster).Return(tc.states, tc.readErr)
			manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, workload)
			require.ErrorIs(t, manager.DrainClusterNode(t.Context(), clusterUUID, deleteNodeUUID, strategies.DrainOptions{}), strategies.ErrDrainTimeout)
		})
	}
}

func TestCordonResultDoesNotDependOnTheMachineAnnotation(t *testing.T) {
	ctrl := gomock.NewController(t)
	resources := mocks.NewMockForManagingClusterResources(ctrl)
	machines := mocks.NewMockForManagingClusterMachines(ctrl)
	workload := mocks.NewMockForManagingWorkloadResources(ctrl)
	resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil).Times(2)
	machines.EXPECT().GetNodeName(gomock.Any(), clusterUUID, deleteNodeUUID).Return(deleteNodeName, nil).Times(2)
	manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, workload)

	workload.EXPECT().SetCordon(gomock.Any(), nodeActionCluster, deleteNodeName, true).Return(strategies.ErrWorkloadUnavailable)
	require.ErrorIs(t, manager.SetClusterNodeCordon(t.Context(), clusterUUID, deleteNodeUUID, true), strategies.ErrWorkloadUnavailable,
		"a failed cordon records nothing")

	workload.EXPECT().SetCordon(gomock.Any(), nodeActionCluster, deleteNodeName, true)
	machines.EXPECT().SetNodeState(gomock.Any(), clusterUUID, deleteNodeUUID, gomock.Any()).Return(errOffline)
	require.NoError(t, manager.SetClusterNodeCordon(t.Context(), clusterUUID, deleteNodeUUID, true),
		"the Node is cordoned even if the Machine cannot record it")
}

func TestNodeOperationStopsWhenMachineCannotBeResolved(t *testing.T) {
	ctrl := gomock.NewController(t)
	resources := mocks.NewMockForManagingClusterResources(ctrl)
	machines := mocks.NewMockForManagingClusterMachines(ctrl)
	workload := mocks.NewMockForManagingWorkloadResources(ctrl)
	resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil)
	machines.EXPECT().GetNodeName(gomock.Any(), clusterUUID, deleteNodeUUID).Return("", strategies.ErrNodeNotRegistered)
	manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, workload)
	require.ErrorIs(t, manager.DrainClusterNode(t.Context(), clusterUUID, deleteNodeUUID, strategies.DrainOptions{}), strategies.ErrNodeNotRegistered)
}

func TestNodeEnrichmentGroupsReadsAndPreservesUnknown(t *testing.T) {
	ctrl := gomock.NewController(t)
	machines := mocks.NewMockForManagingClusterMachines(ctrl)
	states := mocks.NewMockForManagingWorkloadResources(ctrl)
	machines.EXPECT().GetAllMachines(gomock.Any()).Return([]strategies.ClusterNodeInfo{
		{Name: "m1", NodeName: "n1", ParentCluster: uuids.ClusterID(clusterName), IsCordon: ptr.To(false), IsDraining: ptr.To(false)},
		{Name: "m2", NodeName: "n2", ParentCluster: uuids.ClusterID(clusterName)},
		{Name: "m3", NodeName: "n3", ParentCluster: uuids.ClusterID(secondClusterName)},
		{Name: "m4", NodeName: "n4", ParentCluster: uuids.ClusterID(secondClusterName), IsCordon: ptr.To(true), IsDraining: ptr.To(false)},
	}, nil)
	states.EXPECT().GetNodeStates(gomock.Any(), clusterName).Return(map[string]strategies.WorkloadNodeState{
		"n1": {IsCordon: ptr.To(true), IsDraining: ptr.To(true)}, "n2": {IsCordon: ptr.To(false), IsDraining: ptr.To(false)},
	}, nil).Times(1)
	states.EXPECT().GetNodeStates(gomock.Any(), secondClusterName).Return(nil, errors.New("offline"))
	resources := mocks.NewMockForManagingClusterResources(ctrl)
	resources.EXPECT().GetByUUID(gomock.Any(), uuids.ClusterID(clusterName)).Return(strategies.ClusterInfo{Name: clusterName}, nil)
	resources.EXPECT().GetByUUID(gomock.Any(), uuids.ClusterID(secondClusterName)).Return(strategies.ClusterInfo{Name: secondClusterName}, nil)
	manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, states)
	nodes, err := manager.GetAllNodes(t.Context())
	require.NoError(t, err)
	require.Equal(t, ptr.To(true), nodes[0].IsCordon, "the workload state wins over the Machine annotation")
	require.Equal(t, ptr.To(true), nodes[0].IsDraining)
	require.Equal(t, ptr.To(false), nodes[1].IsCordon)
	require.Nil(t, nodes[2].IsCordon)
	require.Nil(t, nodes[2].IsDraining)
	require.Equal(t, ptr.To(true), nodes[3].IsCordon, "the Machine annotation remains when the workload is unreachable")
	require.Equal(t, ptr.To(false), nodes[3].IsDraining)
}

func TestClusterStateAggregation(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		states                   map[string]strategies.WorkloadNodeState
		wantCordon, wantDraining *bool
	}{
		{"known false", map[string]strategies.WorkloadNodeState{"n1": {IsCordon: ptr.To(false), IsDraining: ptr.To(false)}}, ptr.To(false), ptr.To(false)},
		{"true wins over unknown", map[string]strategies.WorkloadNodeState{"n1": {IsCordon: ptr.To(true), IsDraining: ptr.To(true)}, "n2": {}}, ptr.To(true), ptr.To(true)},
		{"unknown prevents false", map[string]strategies.WorkloadNodeState{"n1": {IsCordon: ptr.To(false), IsDraining: ptr.To(false)}, "n2": {}}, nil, nil},
		{"partial pod read", map[string]strategies.WorkloadNodeState{"n1": {IsCordon: ptr.To(true)}}, ptr.To(true), nil},
		{"offline", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := mocks.NewMockForManagingClusterResources(ctrl)
			states := mocks.NewMockForManagingWorkloadResources(ctrl)
			resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil)
			states.EXPECT().GetNodeStates(gomock.Any(), nodeActionCluster).Return(tc.states, nil)
			states.EXPECT().GetVolumes(gomock.Any(), nodeActionCluster).Return(nil, errOffline).AnyTimes()
			manager := cluster_manager.NewClusterManager(resources, nil, nil, nil, nil, states)
			cluster, err := manager.GetClusterByUUID(t.Context(), clusterUUID)
			require.NoError(t, err)
			require.Equal(t, tc.wantCordon, cluster.IsCordon)
			require.Equal(t, tc.wantDraining, cluster.IsDraining)
		})
	}
}

func TestClusterAggregationOmitsFalseWhenMachineHasNoNode(t *testing.T) {
	ctrl := gomock.NewController(t)
	resources := mocks.NewMockForManagingClusterResources(ctrl)
	states := mocks.NewMockForManagingWorkloadResources(ctrl)
	machines := mocks.NewMockForManagingClusterMachines(ctrl)
	resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: nodeActionCluster, ID: clusterUUID}, nil)
	states.EXPECT().GetNodeStates(gomock.Any(), nodeActionCluster).Return(map[string]strategies.WorkloadNodeState{
		"node": {IsCordon: ptr.To(false), IsDraining: ptr.To(false)},
	}, nil)
	states.EXPECT().GetVolumes(gomock.Any(), nodeActionCluster).Return(nil, errOffline).AnyTimes()
	machines.EXPECT().GetMachinesByCluster(gomock.Any(), clusterUUID).Return([]strategies.ClusterNodeInfo{{NodeName: "node"}, {Name: "registering"}}, nil)
	manager := cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, states)
	cluster, err := manager.GetClusterByUUID(t.Context(), clusterUUID)
	require.NoError(t, err)
	require.Nil(t, cluster.IsCordon)
	require.Nil(t, cluster.IsDraining)
}

// Both calls must start before either is released, without relying on timings.
func TestEnrichmentReadsClustersConcurrentlyAndPreservesOrder(t *testing.T) {
	for _, collection := range []string{"clusters", "nodes"} {
		t.Run(collection, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			resources := mocks.NewMockForManagingClusterResources(ctrl)
			machines := mocks.NewMockForManagingClusterMachines(ctrl)
			states := mocks.NewMockForManagingWorkloadResources(ctrl)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan string, 2)
			release := make(chan struct{})
			defer close(release)
			read := func(ctx context.Context, name string) (map[string]strategies.WorkloadNodeState, error) {
				started <- name
				select {
				case <-release:
					value := name == clusterName
					return map[string]strategies.WorkloadNodeState{
						"n1": {IsCordon: ptr.To(value), IsDraining: ptr.To(false)},
						"n2": {IsCordon: ptr.To(value), IsDraining: ptr.To(false)},
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			states.EXPECT().GetNodeStates(gomock.Any(), clusterName).DoAndReturn(read).Times(1)
			states.EXPECT().GetNodeStates(gomock.Any(), secondClusterName).DoAndReturn(read).Times(1)
			states.EXPECT().GetVolumes(gomock.Any(), gomock.Any()).Return(nil, errOffline).AnyTimes()
			manager := cluster_manager.NewClusterManager(resources, nil, nil, nil, nil, states)
			type result struct {
				names   []string
				cordons []*bool
				err     error
			}
			var run func() result
			var wantNames []string
			var wantCordons []*bool
			if collection == "clusters" {
				resources.EXPECT().List(ctx).Return([]strategies.ClusterInfo{{Name: clusterName}, {Name: secondClusterName}}, nil)
				wantNames = []string{clusterName, secondClusterName}
				wantCordons = []*bool{ptr.To(true), ptr.To(false)}
				run = func() result {
					clusters, err := manager.GetClusters(ctx)
					output := result{err: err}
					for _, cluster := range clusters {
						output.names = append(output.names, cluster.Name)
						output.cordons = append(output.cordons, cluster.IsCordon)
					}
					return output
				}
			} else {
				resources.EXPECT().GetByUUID(gomock.Any(), clusterUUID).Return(strategies.ClusterInfo{Name: clusterName, ID: clusterUUID}, nil)
				resources.EXPECT().GetByUUID(gomock.Any(), uuids.ClusterID(secondClusterName)).Return(strategies.ClusterInfo{Name: secondClusterName, ID: uuids.ClusterID(secondClusterName)}, nil)
				manager = cluster_manager.NewClusterManager(resources, nil, machines, nil, nil, states)
				machines.EXPECT().GetAllMachines(ctx).Return([]strategies.ClusterNodeInfo{
					{Name: "m1", NodeName: "n1", ParentCluster: clusterUUID},
					{Name: "m2", NodeName: "n1", ParentCluster: uuids.ClusterID(secondClusterName)},
					{Name: "m3", NodeName: "n2", ParentCluster: clusterUUID},
				}, nil)
				wantNames = []string{"m1", "m2", "m3"}
				wantCordons = []*bool{ptr.To(true), ptr.To(false), ptr.To(true)}
				run = func() result {
					nodes, err := manager.GetAllNodes(ctx)
					output := result{err: err}
					for _, node := range nodes {
						output.names = append(output.names, node.Name)
						output.cordons = append(output.cordons, node.IsCordon)
					}
					return output
				}
			}
			done := make(chan result, 1)
			go func() { done <- run() }()
			names := make([]string, 0, 2)
			for range 2 {
				select {
				case name := <-started:
					names = append(names, name)
				case <-ctx.Done():
					t.Fatal("cluster reads did not start concurrently")
				}
			}
			require.ElementsMatch(t, []string{clusterName, secondClusterName}, names)
			// Release both reads after verifying they started concurrently.
			release <- struct{}{}
			release <- struct{}{}
			select {
			case output := <-done:
				require.NoError(t, output.err)
				require.Equal(t, wantNames, output.names)
				require.Equal(t, wantCordons, output.cordons)
			case <-ctx.Done():
				t.Fatal("enrichment did not complete")
			}
		})
	}
}
