package model

import (
	"image"
	"math/rand/v2"
	"os"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/editor"
	"github.com/taigrr/crush/internal/shell"
	"github.com/taigrr/crush/internal/ui/util"
)

func (m *UI) openEditor(value string) tea.Cmd {
	tmpfile, err := os.CreateTemp("", "msg_*.md")
	if err != nil {
		return util.ReportError(err)
	}
	tmpPath := tmpfile.Name()
	defer tmpfile.Close() //nolint:errcheck
	if _, err := tmpfile.WriteString(value); err != nil {
		return util.ReportError(err)
	}
	cmd, err := editor.Command(
		"crush",
		tmpPath,
		editor.AtPosition(
			m.textarea.Line()+1,
			m.textarea.Column()+1,
		),
	)
	if err != nil {
		return util.ReportError(err)
	}
	cmd.Env = shell.WithoutProgramResumeToken(os.Environ())
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		defer func() {
			_ = os.Remove(tmpPath)
		}()

		if err != nil {
			return util.ReportError(err)
		}
		content, err := os.ReadFile(tmpPath)
		if err != nil {
			return util.ReportError(err)
		}
		if len(content) == 0 {
			return util.ReportWarn("Message is empty")
		}
		return openEditorMsg{
			Text: strings.TrimSpace(string(content)),
		}
	})
}

// setEditorPrompt configures the textarea prompt function based on whether
// yolo mode is enabled, and updates the cached m.yoloMode used elsewhere
// (e.g. the placeholder text) so both stay in sync from one source of
// truth. Callers must pass the currently-viewed workspace's live value —
// this function does not query the server itself.
func (m *UI) setEditorPrompt(yolo bool) {
	m.yoloMode = yolo
	if m.minimalMode {
		m.textarea.SetPromptFunc(2, m.minimalPromptFunc)
		return
	}
	if yolo {
		m.textarea.SetPromptFunc(4, m.yoloPromptFunc)
		return
	}
	m.textarea.SetPromptFunc(4, m.normalPromptFunc)
}

// normalPromptFunc returns the normal editor prompt style. On the first line
// it shows a themed ">" (or "!" when the input starts with "!"). Subsequent
// lines show the continuation ":::" dots.
func (m *UI) normalPromptFunc(info textarea.PromptInfo) string {
	t := m.com.Styles
	if info.LineNumber == 0 {
		if info.Focused {
			if strings.HasPrefix(m.textarea.Value(), "!") {
				return t.Editor.PromptBangIconFocused.Render()
			}
			return t.Editor.PromptNormalIconFocused.Render()
		}
		if strings.HasPrefix(m.textarea.Value(), "!") {
			return t.Editor.PromptBangIconBlurred.Render()
		}
		return t.Editor.PromptNormalIconBlurred.Render()
	}
	if info.Focused {
		return t.Editor.PromptNormalFocused.Render()
	}
	return t.Editor.PromptNormalBlurred.Render()
}

// minimalPromptFunc is the two-cell rail. Bang and yolo keep their own
// glyphs so a "!" prefix and yolo mode stay visible at the same width.
func (m *UI) minimalPromptFunc(info textarea.PromptInfo) string {
	t := m.com.Styles
	if info.LineNumber == 0 && m.yoloMode {
		if info.Focused {
			return t.Editor.PromptYoloIconFocused.Render()
		}
		return t.Editor.PromptYoloIconBlurred.Render()
	}
	return m.normalPromptFunc(info)
}

// yoloPromptFunc returns the yolo mode editor prompt style with warning icon
// and colored dots. The icon is " ! " to flag the elevated-permission mode,
// distinct from the " $ " bang-mode shell prefix.
func (m *UI) yoloPromptFunc(info textarea.PromptInfo) string {
	t := m.com.Styles
	if info.LineNumber == 0 {
		if info.Focused {
			return t.Editor.PromptYoloIconFocused.Render()
		} else {
			return t.Editor.PromptYoloIconBlurred.Render()
		}
	}
	if info.Focused {
		return t.Editor.PromptYoloDotsFocused.Render()
	}
	return t.Editor.PromptYoloDotsBlurred.Render()
}

// isSessionBusy reports whether the agent is running a turn for the session
// currently open in this UI. A workspace hosts many sessions (swarm workers,
// other clients), so anything that reflects or gates what the user sees in
// the open session (cancel hints, placeholders, /continue, summarize,
// opening the editor, new session, todo spinner, progress bar) must use this
// and not the workspace-wide flag; otherwise a sibling session streaming in
// the background makes the idle session the user is looking at behave as if
// it were busy. When no session is open it falls back to the workspace-wide
// flag.
func (m *UI) isSessionBusy() bool {
	if !m.com.Workspace.AgentIsReady() {
		return false
	}
	if m.hasSession() {
		return m.com.Workspace.AgentIsSessionBusy(m.session.ID)
	}
	return m.com.Workspace.AgentIsBusy()
}

// isWorkspaceBusy reports whether any session in the workspace is running a
// turn. Use this only for side effects that are shared across sessions:
// stopping LSP clients (shared by every session's tool calls) and messaging
// about model/reasoning changes, which the server applies through
// UpdateModelsWhenIdle only once the whole agent is idle.
func (m *UI) isWorkspaceBusy() bool {
	return m.com.Workspace.AgentIsReady() &&
		m.com.Workspace.AgentIsBusy()
}

// hasSession returns true if there is an active session with a valid ID.
func (m *UI) hasSession() bool {
	return m.session != nil && m.session.ID != ""
}

// mimeOf detects the MIME type of the given content.
func (m *UI) randomizePlaceholders() {
	m.workingPlaceholder = workingPlaceholders[rand.IntN(len(workingPlaceholders))]
	m.readyPlaceholder = readyPlaceholders[rand.IntN(len(readyPlaceholders))]
}

// editorContentWidth returns the width the editor block (attachments row
// + textarea) is rendered at. It must exactly match the width passed to
// renderEditorView in Draw so mouse hit-testing on the attachments row
// agrees with what was actually drawn.
func (m *UI) editorContentWidth() int {
	return m.layout.editor.Dx()
}

// handleAttachmentClick handles a click on the pending-attachments row of
// the composer (always the first line of the rendered editor block, see
// renderEditorView). Attachment chips are removable by click; this is
// additive to the existing keyboard delete-mode flow and does not touch
// it. Returns true when the click landed on an attachment chip and was
// handled.
func (m *UI) handleAttachmentClick(msg tea.MouseClickMsg) bool {
	if len(m.attachments.List()) == 0 {
		return false
	}
	// The completions popup renders upward from the textarea cursor and
	// the compact details overlay can both cover the attachments row; if
	// either is open a click there belongs to the overlay, not a chip.
	if m.completionsOpen || (m.isCompact && m.detailsOpen) {
		return false
	}
	if msg.Y != m.layout.editor.Min.Y {
		return false
	}
	if !image.Pt(msg.X, msg.Y).In(m.layout.editor) {
		return false
	}
	x := msg.X - m.layout.editor.Min.X
	return m.attachments.HandleMouseClick(x, m.editorContentWidth())
}

// renderEditorView renders the editor view with attachments if any.
func (m *UI) renderEditorView(width int) string {
	var attachmentsView string
	if len(m.attachments.List()) > 0 {
		attachmentsView = m.attachments.Render(width)
	}
	parts := []string{attachmentsView, m.textarea.View(), ""}
	if m.minimalMode {
		parts = parts[:0]
		if attachmentsView != "" {
			parts = append(parts, attachmentsView)
		}
		parts = append(parts, m.textarea.View(), "")
	}
	return strings.Join(parts, "\n")
}
