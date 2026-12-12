package model

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/agent/tools/mcp"
	"github.com/taigrr/crush/internal/workspace"
)

func TestApplyMCPStatesIgnoresStaleAndFailedSnapshots(t *testing.T) {
	t.Parallel()

	m := &UI{mcpStates: map[string]mcp.ClientInfo{}}
	starting := map[string]mcp.ClientInfo{"linear": {Name: "linear", State: mcp.StateStarting}}
	connected := map[string]mcp.ClientInfo{"linear": {Name: "linear", State: mcp.StateConnected}}

	// Fetch 2 (issued on resubscribe) lands before fetch 1 (issued
	// before the stream dropped). The older result must not win.
	m.applyMCPStates(mcpStateChangedMsg{states: connected, seq: 2})
	m.applyMCPStates(mcpStateChangedMsg{states: starting, seq: 1})
	require.Equal(t, mcp.StateConnected, m.mcpStates["linear"].State)

	// A failed fetch (server unreachable) must not wipe state.
	m.applyMCPStates(mcpStateChangedMsg{states: nil, seq: 3})
	require.Equal(t, mcp.StateConnected, m.mcpStates["linear"].State)

	// A newer successful snapshot replaces state wholesale.
	m.applyMCPStates(mcpStateChangedMsg{states: map[string]mcp.ClientInfo{}, seq: 4})
	require.Empty(t, m.mcpStates)
}

func TestApplyLSPStatesIgnoresStaleAndFailedSnapshots(t *testing.T) {
	t.Parallel()

	m := &UI{lspStates: map[string]workspace.LSPClientInfo{}}
	m.applyLSPStates(lspStateChangedMsg{states: map[string]workspace.LSPClientInfo{"gopls": {Name: "gopls"}}, seq: 2})
	m.applyLSPStates(lspStateChangedMsg{states: map[string]workspace.LSPClientInfo{}, seq: 1})
	m.applyLSPStates(lspStateChangedMsg{states: nil, seq: 3})
	require.Contains(t, m.lspStates, "gopls")
}
