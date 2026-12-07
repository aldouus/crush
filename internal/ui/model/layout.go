package model

import (
	"image"
	"slices"

	"charm.land/bubbles/v2/help"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/ultraviolet/layout"
	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/ui/chat"
	fimage "github.com/taigrr/crush/internal/ui/image"
	"github.com/taigrr/crush/internal/ui/util"
)

// ShortHelp implements [help.KeyMap].
func (m *UI) currentModelSupportsImages() bool {
	cfg := m.com.Config()
	if cfg == nil {
		return false
	}
	agentCfg, ok := cfg.Agents[config.AgentCoder]
	if !ok {
		return false
	}
	model := cfg.GetModelByType(agentCfg.Model)
	return model != nil && model.SupportsImages
}

// imageConfig returns an ImageConfig for inline image rendering if the terminal
// supports it, or nil otherwise.
func (m *UI) imageConfig() *chat.ImageConfig {
	if !m.caps.SupportsKittyGraphics() {
		return nil
	}
	cellW, cellH := m.caps.CellSize()
	if cellW == 0 || cellH == 0 {
		return nil
	}
	_, isTmux := m.caps.Env.LookupEnv("TMUX")

	maxCols := min(80, m.caps.Columns-10)
	maxRows := min(20, m.caps.Rows/3)

	return &chat.ImageConfig{
		Encoding:   fimage.EncodingKitty,
		CellWidth:  cellW,
		CellHeight: cellH,
		Tmux:       isTmux,
		MaxCols:    maxCols,
		MaxRows:    maxRows,
	}
}

// toggleCompactMode toggles compact mode between uiChat and uiChatCompact states.
func (m *UI) toggleCompactMode() tea.Cmd {
	m.forceCompactMode = !m.forceCompactMode

	// Apply locally now; persist in the background.
	m.updateLayoutAndSize()
	ws, compact := m.com.Workspace, m.forceCompactMode
	return func() tea.Msg {
		if err := ws.SetCompactMode(config.ScopeGlobal, compact); err != nil {
			return util.ReportError(err)()
		}
		return nil
	}
}

// toggleMinimalMode flips the flat visual mode and persists it.
func (m *UI) toggleMinimalMode() tea.Cmd {
	m.minimalMode = !m.minimalMode
	if m.minimalMode {
		m.textarea.MinHeight = 1
		m.textarea.SetPromptFunc(2, m.normalPromptFunc)
	} else {
		m.textarea.MinHeight = TextareaMinHeight
		m.setEditorPrompt(m.yoloMode)
	}
	m.applyMinimalStyles()
	m.updateLayoutAndSize()

	enabled := m.minimalMode
	ws := m.com.Workspace
	if cfg := m.com.Config(); cfg != nil && cfg.Options != nil && cfg.Options.TUI != nil {
		cfg.Options.TUI.MinimalMode = enabled
	}
	return func() tea.Msg {
		if err := ws.SetConfigField(config.ScopeGlobal, "options.tui.minimal_mode", enabled); err != nil {
			return util.ReportError(err)()
		}
		status := "disabled"
		if enabled {
			status = "enabled"
		}
		return util.NewInfoMsg("Minimal mode " + status)
	}
}

// updateLayoutAndSize updates the layout and sizes of UI components.
func (m *UI) updateLayoutAndSize() {
	// Determine if we should be in compact mode
	if m.state == uiChat {
		if m.forceCompactMode {
			m.isCompact = true
		} else if m.width < compactModeWidthBreakpoint || m.height < compactModeHeightBreakpoint {
			m.isCompact = true
		} else {
			m.isCompact = false
		}
	}

	// First pass sizes components from the current textarea height.
	m.layout = m.generateLayout(m.width, m.height)
	prevHeight := m.textarea.Height()
	m.updateSize()

	// SetWidth can change textarea height due to soft-wrap recalculation.
	// If that happens, run one reconciliation pass with the new height.
	if m.textarea.Height() != prevHeight {
		m.layout = m.generateLayout(m.width, m.height)
		m.updateSize()
	}
}

// handleTextareaHeightChange checks whether the textarea height changed and,
// if so, recalculates the layout. When the chat is in follow mode it keeps
// the view scrolled to the bottom. The returned command, if non-nil, must be
// batched by the caller.
func (m *UI) handleTextareaHeightChange(prevHeight int) tea.Cmd {
	if m.textarea.Height() == prevHeight {
		return nil
	}
	m.updateLayoutAndSize()
	if m.state == uiChat && m.chat.Follow() {
		m.chat.ScrollToBottom()
	}
	return nil
}

// updateTextarea updates the textarea for msg and then reconciles layout if
// the textarea height changed as a result.
func (m *UI) updateTextarea(msg tea.Msg) tea.Cmd {
	return m.updateTextareaWithPrevHeight(msg, m.textarea.Height())
}

// updateTextareaWithPrevHeight is for cases when the height of the layout may
// have changed.
//
// Particularly, it's for cases where the textarea changes before
// textarea.Update is called (for example, SetValue, Reset, and InsertRune). We
// pass the height from before those changes took place so we can compare
// "before" vs "after" sizing and recalculate the layout if the textarea grew
// or shrank.
func (m *UI) updateTextareaWithPrevHeight(msg tea.Msg, prevHeight int) tea.Cmd {
	ta, cmd := m.textarea.Update(msg)
	m.textarea = ta
	return tea.Batch(cmd, m.handleTextareaHeightChange(prevHeight))
}

// updateSize updates the sizes of UI components based on the current layout.
func (m *UI) updateSize() {
	m.invalidateFrames()

	// Set status width
	m.status.SetWidth(m.layout.status.Dx())

	m.chat.SetSize(m.layout.main.Dx(), m.layout.main.Dy())
	m.textarea.MaxHeight = TextareaMaxHeight
	m.textarea.SetWidth(m.layout.editor.Dx())
	m.renderPills()

	// Handle different app states
	switch m.state {
	case uiChat:
		if !m.isCompact {
			m.cacheSidebarLogo(m.layout.sidebar.Dx())
		}
	}
}

// generateLayout calculates the layout rectangles for all UI components based
// on the current UI state and terminal dimensions.
func (m *UI) generateLayout(w, h int) uiLayout {
	// The screen area we're working with
	area := image.Rect(0, 0, w, h)

	// The help height
	helpHeight := 1
	// The editor height: textarea height + margin for attachments and bottom spacing.
	// Minimal mode is one line until the text wraps, with no reserved margin.
	editorMargin := editorHeightMargin
	if m.minimalMode {
		// One blank row above the composer and one below it, plus the
		// attachments row when there is one.
		editorMargin = 2
		if len(m.attachments.List()) > 0 {
			editorMargin = 3
		}
	}
	editorHeight := m.textarea.Height() + editorMargin
	// The sidebar width
	sidebarWidth := 30
	// The header height
	const landingHeaderHeight = 4

	// Minimal mode always draws a single status line (see draw.go), so
	// never reserve the multi-row full-help band while it is on.
	var helpKeyMap help.KeyMap = m
	if !m.minimalMode && m.status != nil && m.status.ShowingAll() {
		for _, row := range helpKeyMap.FullHelp() {
			helpHeight = max(helpHeight, len(row))
		}
	}

	// Add app margins
	var appRect, helpRect image.Rectangle
	layout.Vertical(
		layout.Len(area.Dy()-helpHeight),
		layout.Len(helpHeight),
	).Split(area).Assign(&appRect, &helpRect)
	if m.minimalMode {
		helpRect.Min.Y = helpRect.Max.Y - helpHeight
		appRect.Max.Y = helpRect.Min.Y
	} else {
		appRect.Min.Y += 1
		appRect.Max.Y -= 1
		helpRect.Min.Y -= 1
		appRect.Min.X += 1
		appRect.Max.X -= 1

		if slices.Contains([]uiState{uiOnboarding, uiLanding}, m.state) {
			// extra padding on left and right for these states
			appRect.Min.X += 1
			appRect.Max.X -= 1
		}
	}

	uiLayout := uiLayout{
		area:   area,
		status: helpRect,
	}

	// Carve the left session navigator off the left edge when visible
	// (chat and landing only). The remaining appRect flows to the normal
	// per-state layout below, so the main pane and right sidebar simply
	// get less width.
	if m.leftSidebarVisible && (m.state == uiChat || m.state == uiLanding) {
		w := min(m.leftSidebarWidth, max(0, appRect.Dx()-10))
		if w > 0 {
			var leftRect image.Rectangle
			layout.Horizontal(
				layout.Len(w),
				layout.Fill(1),
			).Split(appRect).Assign(&leftRect, &appRect)
			// Gap between the navigator and the main content.
			appRect.Min.X += 1
			uiLayout.leftSidebar = leftRect
		}
	}

	// Handle different app states
	switch m.state {
	case uiOnboarding:
		// Layout
		//
		// header
		// ------
		// main
		// ------
		// help

		headerHeight := landingHeaderHeight
		if m.minimalMode {
			headerHeight = 0
		}
		var headerRect, mainRect image.Rectangle
		layout.Vertical(
			layout.Len(headerHeight),
			layout.Fill(1),
		).Split(appRect).Assign(&headerRect, &mainRect)
		if headerHeight > 0 {
			uiLayout.header = headerRect
		}
		uiLayout.main = mainRect

	case uiLanding:
		// Layout
		//
		// header
		// ------
		// main
		// ------
		// editor
		// ------
		// help
		headerHeight := landingHeaderHeight
		if m.minimalMode {
			headerHeight = 0
		}
		var headerRect, mainRect image.Rectangle
		layout.Vertical(
			layout.Len(headerHeight),
			layout.Fill(1),
		).Split(appRect).Assign(&headerRect, &mainRect)
		var editorRect image.Rectangle
		layout.Vertical(
			layout.Len(mainRect.Dy()-editorHeight),
			layout.Fill(1),
		).Split(mainRect).Assign(&mainRect, &editorRect)
		if !m.minimalMode {
			// Remove extra padding from editor (but keep it for header and main)
			editorRect.Min.X -= 1
			editorRect.Max.X += 1
		} else if editorRect.Dy() > 0 {
			editorRect.Min.Y++
		}
		if headerHeight > 0 {
			uiLayout.header = headerRect
		}
		uiLayout.main = mainRect
		uiLayout.editor = editorRect

	case uiChat:
		if m.isCompact {
			// Layout
			//
			// compact-header
			// ------
			// main
			// ------
			// editor
			// ------
			// help
			compactHeaderHeight := 1
			if m.minimalMode {
				compactHeaderHeight = 0
			}
			var headerRect, mainRect image.Rectangle
			layout.Vertical(
				layout.Len(compactHeaderHeight),
				layout.Fill(1),
			).Split(appRect).Assign(&headerRect, &mainRect)
			detailsHeight := min(sessionDetailsMaxHeight, area.Dy()-1) // One row for the header
			var sessionDetailsArea image.Rectangle
			layout.Vertical(
				layout.Len(detailsHeight),
				layout.Fill(1),
			).Split(appRect).Assign(&sessionDetailsArea, new(image.Rectangle))
			uiLayout.sessionDetails = sessionDetailsArea
			uiLayout.sessionDetails.Min.Y += compactHeaderHeight // adjust for header
			if !m.minimalMode {
				// Add one line gap between header and main content
				mainRect.Min.Y += 1
			}
			var editorRect image.Rectangle
			layout.Vertical(
				layout.Len(mainRect.Dy()-editorHeight),
				layout.Fill(1),
			).Split(mainRect).Assign(&mainRect, &editorRect)
			mainRect.Max.X -= 1 // Add padding right
			if compactHeaderHeight > 0 {
				uiLayout.header = headerRect
			}
			pillsHeight := m.pillsAreaHeight()
			if pillsHeight > 0 {
				if m.minimalMode {
					pillsHeight++
				}
				pillsHeight = min(pillsHeight, mainRect.Dy())
				var chatRect, pillsRect image.Rectangle
				layout.Vertical(
					layout.Len(mainRect.Dy()-pillsHeight),
					layout.Fill(1),
				).Split(mainRect).Assign(&chatRect, &pillsRect)
				uiLayout.main = chatRect
				if m.minimalMode {
					pillsRect.Min.Y++
				}
				uiLayout.pills = pillsRect
			} else {
				uiLayout.main = mainRect
			}
			if !m.minimalMode {
				uiLayout.main.Max.Y -= 1
			} else if editorRect.Dy() > 0 {
				editorRect.Min.Y++
			}
			uiLayout.editor = editorRect
		} else {
			// Layout
			//
			// ------|---
			// main  |
			// ------| side
			// editor|
			// ----------
			// help

			var mainRect, sideRect image.Rectangle
			if m.chatFullscreen {
				// Fullscreen: no right sidebar; chat takes the full width.
				mainRect = appRect
			} else {
				layout.Horizontal(
					layout.Len(appRect.Dx()-sidebarWidth),
					layout.Fill(1),
				).Split(appRect).Assign(&mainRect, &sideRect)
				// Add padding left
				sideRect.Min.X += 1
				uiLayout.sidebar = sideRect
			}
			var editorRect image.Rectangle
			layout.Vertical(
				layout.Len(mainRect.Dy()-editorHeight),
				layout.Fill(1),
			).Split(mainRect).Assign(&mainRect, &editorRect)
			mainRect.Max.X -= 1 // Add padding right
			pillsHeight := m.pillsAreaHeight()
			if pillsHeight > 0 {
				if m.minimalMode {
					pillsHeight++
				}
				pillsHeight = min(pillsHeight, mainRect.Dy())
				var chatRect, pillsRect image.Rectangle
				layout.Vertical(
					layout.Len(mainRect.Dy()-pillsHeight),
					layout.Fill(1),
				).Split(mainRect).Assign(&chatRect, &pillsRect)
				uiLayout.main = chatRect
				if m.minimalMode {
					pillsRect.Min.Y++
				}
				uiLayout.pills = pillsRect
			} else {
				uiLayout.main = mainRect
			}
			if !m.minimalMode {
				uiLayout.main.Max.Y -= 1
			} else if editorRect.Dy() > 0 {
				editorRect.Min.Y++
			}
			uiLayout.editor = editorRect
		}
	}

	return uiLayout
}
