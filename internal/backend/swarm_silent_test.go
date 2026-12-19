package backend

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSwarmNodesSilentErrorReasons(t *testing.T) {
	t.Parallel()

	err := &SwarmNodesSilentError{
		Nodes:  []string{"laptop", "mini2", "mini3"},
		Window: 5 * time.Second,
		Failures: []SwarmNodeFailure{
			{Node: "laptop", Reason: SwarmNodeNoRoute, LastSeen: time.Now().Add(-90 * time.Second)},
			{Node: "mini2", Reason: SwarmNodeNoReply},
			{Node: "mini3", Reason: SwarmNodeNoReply},
		},
	}
	msg := err.Error()
	require.Contains(t, msg, "node laptop (last seen 1m30s ago) not connected to this node's mesh")
	require.Contains(t, msg, "nodes mini2, mini3 connected but did not answer within 5s")

	legacy := &SwarmNodesSilentError{Nodes: []string{"mini1"}, Window: 1500 * time.Millisecond}
	require.Equal(t, "node mini1 did not answer within 1.5s", legacy.Error())
}
