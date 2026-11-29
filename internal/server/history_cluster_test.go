package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/backend"
)

func TestClusterHistorySearchOverMesh(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	a, ac := newClusterTestServer(t)
	b, bc := newClusterTestServer(t)
	pairServers(t, ctx, a, b, ac, bc)
	bID := b.cluster.Identity().ID

	params := backend.ClusterHistoryParams{Query: "anything", AllWorkspaces: true, Nodes: backend.HistoryNodesCluster, Limit: 10}
	require.Eventually(t, func() bool {
		res, err := a.backend.SearchClusterHistory(ctx, "", params)
		if err != nil || len(res.Nodes) != 2 {
			return false
		}
		for _, n := range res.Nodes {
			if n.Status != backend.NodeHistoryOK {
				return false
			}
		}
		return true
	}, 30*time.Second, 200*time.Millisecond, "both nodes answer over the mesh")

	params.Nodes = bID[:8]
	res, err := a.backend.SearchClusterHistory(ctx, "", params)
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	require.Equal(t, bID, res.Nodes[0].NodeID)
	require.Equal(t, backend.NodeHistoryOK, res.Nodes[0].Status)
	require.Empty(t, res.Hits)
}
