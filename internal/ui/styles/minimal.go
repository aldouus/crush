package styles

import "charm.land/lipgloss/v2"

const DefaultEditorMinHeight = 3

// Presentation defines layout and rendering choices shared by all themes.
type Presentation struct {
	Minimal                                   bool
	FrameMargin, LandingHeader, CompactHeader int
	ChatGap, QueueGap                         int
	EditorMinHeight, PromptWidth              int
	RecentSessions                            int
	PlainTitles, Wordmark, ResourceCounts     bool
	CollapseTools, ModelStatus                bool
}

// DefaultPresentation supplies the standard layout, including onboarding.
func DefaultPresentation() Presentation {
	return Presentation{
		FrameMargin: 1, LandingHeader: 4, CompactHeader: 1,
		ChatGap: 1, QueueGap: 1,
		EditorMinHeight: DefaultEditorMinHeight, PromptWidth: 4,
	}
}

// WithMinimal restores the theme from its palette without storing a second
// copy of every style or reloading a user theme from disk.
func (s Styles) WithMinimal(enabled bool) Styles {
	if s.Presentation.Minimal == enabled || s.palette == nil {
		return s
	}
	if !enabled {
		return QuickStyle(*s.palette)
	}
	s.Presentation = Presentation{
		Minimal: true, ChatGap: 1, QueueGap: 2, EditorMinHeight: 1, PromptWidth: 2,
		RecentSessions: 3, PlainTitles: true, Wordmark: true, ResourceCounts: true,
		CollapseTools: true, ModelStatus: true,
	}
	thin := lipgloss.NormalBorder()
	s.Dialog.View = s.Dialog.View.BorderStyle(thin).BorderForeground(s.Section.Line.GetForeground())
	s.Dialog.Quit.Frame = s.Dialog.Quit.Frame.BorderStyle(thin)
	s.Dialog.Sessions.DeletingView = s.Dialog.Sessions.DeletingView.BorderStyle(thin)
	s.Dialog.Sessions.RenamingView = s.Dialog.Sessions.RenamingView.BorderStyle(thin)
	s.Dialog.Sessions.ArchivingView = s.Dialog.Sessions.ArchivingView.BorderStyle(thin)
	s.Messages.UserFocused = s.Messages.UserFocused.BorderStyle(thin)
	s.Messages.AssistantFocused = s.Messages.AssistantFocused.BorderStyle(thin)
	s.Messages.ToolCallFocused = s.Messages.ToolCallFocused.BorderStyle(thin)
	s.Messages.ThinkingBox = s.Messages.ThinkingBox.UnsetBackground()
	s.Tool.ContentBg = s.Tool.ContentBg.UnsetBackground()
	s.Tool.ContentLine = s.Tool.ContentLine.UnsetBackground()
	s.Tool.ContentTruncation = s.Tool.ContentTruncation.UnsetBackground()
	s.Tool.ContentCodeLine = s.Tool.ContentCodeLine.UnsetBackground()
	s.Tool.ContentCodeTruncation = s.Tool.ContentCodeTruncation.UnsetBackground()
	s.Tool.ContentCodeBg = nil
	s.Tool.ContentLineNumber = s.Tool.ContentLineNumber.UnsetBackground()
	s.Tool.DiffTruncation = s.Tool.DiffTruncation.UnsetBackground()
	s.Editor.PromptNormalIconFocused = s.Editor.PromptNormalIconFocused.SetString("┃ ")
	s.Editor.PromptNormalIconBlurred = s.Editor.PromptNormalIconBlurred.SetString("┃ ")
	s.Editor.PromptNormalFocused = s.Editor.PromptNormalIconFocused
	s.Editor.PromptNormalBlurred = s.Editor.PromptNormalIconBlurred
	s.Editor.PromptBangIconFocused = s.Editor.PromptBangIconFocused.SetString("$ ")
	s.Editor.PromptBangIconBlurred = s.Editor.PromptBangIconBlurred.SetString("$ ")
	return s
}
