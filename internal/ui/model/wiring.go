package model

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"github.com/taigrr/crush/internal/pubsub"
	"github.com/taigrr/crush/internal/skills"
	"github.com/taigrr/crush/internal/ui/common"
	"github.com/taigrr/crush/internal/ui/util"
	"github.com/taigrr/crush/internal/workspace"
)

func (m *UI) runMCPPrompt(clientID, promptID string, arguments map[string]string) tea.Cmd {
	load := func() tea.Msg {
		prompt, err := m.com.Workspace.GetMCPPrompt(clientID, promptID, arguments)
		if err != nil {
			// TODO: make this better
			return util.ReportError(err)()
		}

		if prompt == "" {
			return nil
		}
		return sendMessageMsg{
			Content: prompt,
		}
	}

	var cmds []tea.Cmd
	if cmd := m.dialog.StartLoading(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	cmds = append(cmds, load, func() tea.Msg {
		return closeDialogMsg{}
	})

	return tea.Sequence(cmds...)
}

func (m *UI) handleStateChanged() tea.Cmd {
	m.mcpFetchSeq++
	seq := m.mcpFetchSeq
	ws := m.com.Workspace
	return func() tea.Msg {
		ws.UpdateAgentModel(context.Background())
		return mcpStateChangedMsg{states: ws.MCPGetStates(), seq: seq}
	}
}

func (m *UI) loadInitialLSPStates() tea.Cmd {
	m.lspFetchSeq++
	seq := m.lspFetchSeq
	ws := m.com.Workspace
	return func() tea.Msg {
		return lspStateChangedMsg{states: ws.LSPGetStates(), seq: seq}
	}
}

func (m *UI) loadInitialMCPStates() tea.Cmd {
	m.mcpFetchSeq++
	seq := m.mcpFetchSeq
	ws := m.com.Workspace
	return func() tea.Msg {
		return mcpStateChangedMsg{states: ws.MCPGetStates(), seq: seq}
	}
}

// applyMCPStates replaces the MCP snapshot with msg unless it is older
// than one already applied, or the fetch failed (nil states, e.g. while
// the server is unreachable). Either would otherwise clobber fresh
// state with stale state that no later event corrects.
func (m *UI) applyMCPStates(msg mcpStateChangedMsg) {
	if msg.states == nil || msg.seq < m.mcpAppliedSeq {
		return
	}
	m.mcpAppliedSeq = msg.seq
	m.mcpStates = msg.states
}

// applyLSPStates is the LSP counterpart of applyMCPStates.
func (m *UI) applyLSPStates(msg lspStateChangedMsg) {
	if msg.states == nil || msg.seq < m.lspAppliedSeq {
		return
	}
	m.lspAppliedSeq = msg.seq
	m.lspStates = msg.states
}

func (m *UI) loadInitialSkillStates() tea.Cmd {
	return func() tea.Msg {
		return pubsub.Event[skills.Event]{
			Type:    pubsub.UpdatedEvent,
			Payload: skills.Event{States: m.com.Workspace.SkillsGetStates()},
		}
	}
}

func handleMCPPromptsEvent(ws workspace.Workspace, name string) tea.Cmd {
	return func() tea.Msg {
		ws.MCPRefreshPrompts(context.Background(), name)
		return nil
	}
}

func handleMCPToolsEvent(ws workspace.Workspace, name string) tea.Cmd {
	return func() tea.Msg {
		ws.RefreshMCPTools(context.Background(), name)
		return nil
	}
}

func handleMCPResourcesEvent(ws workspace.Workspace, name string) tea.Cmd {
	return func() tea.Msg {
		ws.MCPRefreshResources(context.Background(), name)
		return nil
	}
}

func (m *UI) copyChatHighlight() tea.Cmd {
	text := m.chat.HighlightContent()
	return common.CopyToClipboardWithCallback(
		text,
		"Selected text copied to clipboard",
		func() tea.Msg {
			m.chat.ClearMouse()
			return nil
		},
	)
}

func (m *UI) enableDockerMCP() tea.Msg {
	ctx := context.Background()
	if err := m.com.Workspace.EnableDockerMCP(ctx); err != nil {
		return util.ReportError(err)()
	}

	return util.NewInfoMsg("Docker MCP enabled and started successfully")
}

func (m *UI) disableDockerMCP() tea.Msg {
	if err := m.com.Workspace.DisableDockerMCP(); err != nil {
		return util.ReportError(err)()
	}

	return util.NewInfoMsg("Docker MCP disabled successfully")
}
