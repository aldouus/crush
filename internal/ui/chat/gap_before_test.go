package chat

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/agent"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/ui/list"
	"github.com/taigrr/crush/internal/ui/styles/themes"
)

func TestGapBeforeAfterExpandedAgent(t *testing.T) {
	t.Parallel()

	base := themes.CharmtonePantera()
	sty := base.WithMinimal(true)

	prev := NewAgentToolMessageItem(sty, message.ToolCall{ID: "a", Name: agent.AgentToolName, Finished: true}, &message.ToolResult{Content: "ok"}, false)
	prev.ToggleExpanded()

	next := NewToolMessageItem(sty, "msg", message.ToolCall{ID: "b", Name: "bash", Input: `{"command":"true"}`, Finished: true}, &message.ToolResult{Content: "ok"}, false)
	gap, ok := next.(interface {
		GapBefore(prev list.Item) (int, bool)
	}).GapBefore(prev)
	require.True(t, ok)
	require.Equal(t, 1, gap)
}
