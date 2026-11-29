package backend

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDedupeSwarmMatches(t *testing.T) {
	t.Parallel()
	got := dedupeSwarmMatches([]SwarmLookupResult{
		{SessionID: "a", WorkspaceRoot: "/link/proj", Archived: true},
		{SessionID: "b", NodeID: "remote"},
		{SessionID: "a", WorkspaceID: "ws-1", WorkspaceRoot: "/real/proj"},
		{SessionID: "a", NodeID: "remote", WorkspaceID: "ws-2"},
		{SessionID: "b", WorkspaceRoot: "/x"},
		{SessionID: "c"},
	})
	require.Len(t, got, 3)
	require.Equal(t, "a", got[0].SessionID)
	require.Equal(t, "ws-1", got[0].WorkspaceID, "attached entry preferred")
	require.False(t, got[0].Archived)
	require.Equal(t, "b", got[1].SessionID)
	require.Empty(t, got[1].NodeID, "local entry preferred over remote")
	require.Equal(t, "c", got[2].SessionID)
}
