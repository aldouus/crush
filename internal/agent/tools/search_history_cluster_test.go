package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/fantasy"
)

type fakeClusterSearcher struct {
	gotLimit int
	gotArch  bool
	query    ClusterHistoryQuery
	result   ClusterHistoryResult
	err      error
}

func (f *fakeClusterSearcher) SearchAllWorkspaces(_ context.Context, _, _, _ string, _ *bool, includeArchived bool, limit int) (CrossWorkspaceResult, error) {
	f.gotLimit, f.gotArch = limit, includeArchived
	hits := make([]CrossWorkspaceHit, 0, limit)
	for i := range min(limit, 5) {
		hits = append(hits, CrossWorkspaceHit{SessionID: string(rune('a' + i)), Role: "user", Match: "exact"})
	}
	return CrossWorkspaceResult{Hits: hits, Total: 5}, nil
}

func (f *fakeClusterSearcher) SearchClusterHistory(_ context.Context, _ string, q ClusterHistoryQuery) (ClusterHistoryResult, error) {
	f.query = q
	return f.result, f.err
}

func runSearchHistory(t *testing.T, searcher HistorySearcher, input string) fantasy.ToolResponse {
	t.Helper()
	tool := NewSearchHistoryTool(nil, nil, nil, searcher, "ws")
	resp, err := tool.Run(t.Context(), fantasy.ToolCall{ID: "1", Name: SearchHistoryToolName, Input: input})
	require.NoError(t, err)
	return resp
}

func TestSearchHistoryNodesForwardsQuery(t *testing.T) {
	t.Parallel()
	fake := &fakeClusterSearcher{result: ClusterHistoryResult{
		Total: 3, Offset: 1,
		Hits: []ClusterHistoryHit{{CrossWorkspaceHit: CrossWorkspaceHit{SessionID: "s2", WorkspaceRoot: "/p", Match: "both", CreatedAt: time.Unix(0, 0)}, NodeID: "n2", NodeName: "mini1"}},
		Nodes: []NodeSearchStatus{
			{NodeID: "n1", Name: "laptop", Status: "ok", Total: 1},
			{NodeID: "n2", Name: "mini1", Status: "ok", Total: 2},
			{NodeID: "n3", Name: "mini2", Status: "timeout"},
			{NodeID: "n4", Name: "mini3", Status: "error", Error: "boom"},
		},
	}}
	resp := runSearchHistory(t, fake, `{"query":"deploy","nodes":"cluster","limit":1,"offset":1,"include_archived":true,"all_workspaces":true}`)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, ClusterHistoryQuery{Query: "deploy", IncludeArchived: true, AllWorkspaces: true, Nodes: "cluster", Limit: 1, Offset: 1}, fake.query)
	require.Contains(t, resp.Content, "Matches 2-2 of 3")
	require.Contains(t, resp.Content, "node mini1 · workspace /p")
	require.Contains(t, resp.Content, "offset=2")
	require.Contains(t, resp.Content, "Nodes: laptop ok (1), mini1 ok (2), mini2 timeout, mini3 error (boom)")
}

func TestSearchHistoryNodesRejectsSessionID(t *testing.T) {
	t.Parallel()
	resp := runSearchHistory(t, &fakeClusterSearcher{}, `{"query":"x","nodes":"cluster","session_id":"current"}`)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "session_id")
}

func TestSearchHistoryNodesUnavailable(t *testing.T) {
	t.Parallel()
	resp := runSearchHistory(t, nil, `{"query":"x","nodes":"mini1"}`)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "unavailable")
}

func TestSearchHistoryAllWorkspacesOffset(t *testing.T) {
	t.Parallel()
	fake := &fakeClusterSearcher{}
	resp := runSearchHistory(t, fake, `{"query":"x","all_workspaces":true,"limit":2,"offset":2}`)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, 4, fake.gotLimit, "fetches limit+offset sessions")
	require.False(t, fake.gotArch, "archived excluded by default")
	require.Contains(t, resp.Content, "Matches 3-4 of 5")
	require.Contains(t, resp.Content, "#3 ")
	require.Contains(t, resp.Content, "offset=4")

	resp = runSearchHistory(t, fake, `{"query":"x","all_workspaces":true,"offset":10}`)
	require.Contains(t, resp.Content, "at offset 10")
}

func TestFormatClusterHitsNoMatches(t *testing.T) {
	t.Parallel()
	out := formatClusterHits("q", ClusterHistoryResult{Nodes: []NodeSearchStatus{{Name: "laptop", Status: "ok"}, {Name: "mini", Status: "offline"}}})
	require.Contains(t, out, "No matches for \"q\" across nodes.")
	require.Contains(t, out, "Nodes: laptop ok (0), mini offline")
}

func TestSearchHistoryNodesFailureShowsNodes(t *testing.T) {
	t.Parallel()
	fake := &fakeClusterSearcher{
		err:    errors.New("no node answered"),
		result: ClusterHistoryResult{Nodes: []NodeSearchStatus{{Name: "mini1", Status: "timeout"}}},
	}
	resp := runSearchHistory(t, fake, `{"query":"x","nodes":"mini1"}`)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "no node answered")
	require.Contains(t, resp.Content, "Nodes: mini1 timeout")
}
