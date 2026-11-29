package backend

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/proto"
)

func historyAnswer(id string, total int, hits ...proto.SessionHit) nodeHistoryAnswer {
	ans := nodeHistoryAnswer{status: NodeHistoryStatus{NodeID: id, Name: "name-" + id, Status: NodeHistoryOK, Total: total}}
	for _, h := range hits {
		ans.res.Hits = append(ans.res.Hits, proto.NodeSessionHit{SessionHit: h, NodeID: id})
	}
	ans.res.Total = total
	return ans
}

func TestMergeClusterHistoryRanksAcrossNodes(t *testing.T) {
	t.Parallel()
	answers := []nodeHistoryAnswer{
		historyAnswer("a", 2, proto.SessionHit{SessionID: "a1", Score: 0.9}, proto.SessionHit{SessionID: "a2", Score: 0.3}),
		historyAnswer("b", 2, proto.SessionHit{SessionID: "b1", Score: 0.5}, proto.SessionHit{SessionID: "b2", Score: 0.1}),
		{status: NodeHistoryStatus{NodeID: "c", Name: "slow", Status: NodeHistoryTimedOut}},
	}

	res := mergeClusterHistory(answers, 0, 10)
	require.Equal(t, 4, res.Total)
	ids := make([]string, 0, len(res.Hits))
	for _, h := range res.Hits {
		ids = append(ids, h.SessionID)
	}
	require.Equal(t, []string{"a1", "b1", "a2", "b2"}, ids)
	require.Equal(t, "b", res.Hits[1].NodeID)
	require.Equal(t, "name-b", res.Hits[1].NodeName)
	require.Len(t, res.Nodes, 3)
	require.Equal(t, NodeHistoryTimedOut, res.Nodes[2].Status)
}

func TestMergeClusterHistoryPaginates(t *testing.T) {
	t.Parallel()
	answers := []nodeHistoryAnswer{
		historyAnswer("a", 5, proto.SessionHit{SessionID: "a1", Score: 0.9}, proto.SessionHit{SessionID: "a2", Score: 0.3}),
		historyAnswer("b", 7, proto.SessionHit{SessionID: "b1", Score: 0.5}, proto.SessionHit{SessionID: "b2", Score: 0.1}),
	}

	res := mergeClusterHistory(answers, 1, 2)
	require.Equal(t, 12, res.Total, "total sums every node's total")
	require.Equal(t, 1, res.Offset)
	require.Len(t, res.Hits, 2)
	require.Equal(t, "b1", res.Hits[0].SessionID)
	require.Equal(t, "a2", res.Hits[1].SessionID)

	require.Empty(t, mergeClusterHistory(answers, 10, 2).Hits)
}

func TestMergeClusterHistoryDedupsReplicas(t *testing.T) {
	t.Parallel()
	answers := []nodeHistoryAnswer{
		historyAnswer("a", 1, proto.SessionHit{SessionID: "s", Score: 0.4}),
		historyAnswer("b", 1, proto.SessionHit{SessionID: "s", Score: 0.8}),
	}
	res := mergeClusterHistory(answers, 0, 10)
	require.Equal(t, 1, res.Total)
	require.Len(t, res.Hits, 1)
	require.Equal(t, "b", res.Hits[0].NodeID, "the best-scoring copy wins")
}

func TestMergeClusterHistoryTieBreakIsStable(t *testing.T) {
	t.Parallel()
	answers := []nodeHistoryAnswer{
		historyAnswer("b", 1, proto.SessionHit{SessionID: "x", Score: 0.5}),
		historyAnswer("a", 1, proto.SessionHit{SessionID: "y", Score: 0.5}),
	}
	res := mergeClusterHistory(answers, 0, 10)
	require.Equal(t, "a", res.Hits[0].NodeID)
}

// fakeHistoryBridge is a cluster bridge whose remote history search is
// scripted per node.
type fakeHistoryBridge struct {
	ClusterBridge
	search func(ctx context.Context, nodeID string) (proto.NodeSearchHistoryResult, error)
}

func (f *fakeHistoryBridge) NodeID() string { return "self" }

func (f *fakeHistoryBridge) SearchRemoteHistory(ctx context.Context, nodeID string, _ proto.NodeSearchHistoryParams) (proto.NodeSearchHistoryResult, error) {
	return f.search(ctx, nodeID)
}

func TestSearchHistoryTargetStatuses(t *testing.T) {
	t.Parallel()
	b := &Backend{}
	b.SetClusterBridge(&fakeHistoryBridge{search: func(ctx context.Context, nodeID string) (proto.NodeSearchHistoryResult, error) {
		switch nodeID {
		case "slow":
			<-ctx.Done()
			return proto.NodeSearchHistoryResult{}, ctx.Err()
		case "stuck":
			time.Sleep(time.Second)
			return proto.NodeSearchHistoryResult{}, nil
		case "bad":
			return proto.NodeSearchHistoryResult{}, errors.New("boom")
		default:
			return proto.NodeSearchHistoryResult{Total: 3}, nil
		}
	}})
	req := proto.NodeSearchHistoryParams{Query: "q"}
	run := func(id string, online bool) NodeHistoryStatus {
		return b.searchHistoryTarget(t.Context(), historyTarget{id: id, name: id, online: online}, req, 50*time.Millisecond).status
	}

	ok := run("good", true)
	require.Equal(t, NodeHistoryOK, ok.Status)
	require.Equal(t, 3, ok.Total)
	require.Equal(t, NodeHistoryTimedOut, run("slow", true).Status)

	start := time.Now()
	require.Equal(t, NodeHistoryTimedOut, run("stuck", true).Status, "a node ignoring its context is still cut off")
	require.Less(t, time.Since(start), 500*time.Millisecond)

	bad := run("bad", true)
	require.Equal(t, NodeHistoryError, bad.Status)
	require.Equal(t, "boom", bad.Error)
	require.Equal(t, NodeHistoryOffline, run("gone", false).Status)
}

func TestHistoryTargetsWithoutCluster(t *testing.T) {
	t.Parallel()
	b := &Backend{}
	for _, scope := range []string{"", "current", "cluster"} {
		targets, err := b.historyTargets(t.Context(), scope)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.True(t, targets[0].self)
	}
	_, err := b.historyTargets(t.Context(), "mini1")
	require.ErrorIs(t, err, ErrNoCluster)
}
