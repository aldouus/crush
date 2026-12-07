package model

import (
	"strconv"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/question"
	"github.com/taigrr/crush/internal/session"
	"github.com/taigrr/crush/internal/ui/attachments"
	"github.com/taigrr/crush/internal/ui/chat"
	"github.com/taigrr/crush/internal/ui/common"
	"github.com/taigrr/crush/internal/ui/styles"
)

// testMessageItem is a minimal chat item used to populate the chat list
// without pulling in full message rendering machinery.
type testMessageItem struct {
	id   string
	text string
}

func (m testMessageItem) ID() string               { return m.id }
func (m testMessageItem) Render(int) string        { return m.text }
func (m testMessageItem) RawRender(int) string     { return m.text }
func (m testMessageItem) Version() uint64          { return 0 }
func (m testMessageItem) Finished() bool           { return true }
func (m testMessageItem) SetStyles(*styles.Styles) {}

var _ chat.MessageItem = testMessageItem{}

// newTestUI builds a focused uiChat model with dynamic textarea sizing enabled.
// It intentionally keeps dependencies minimal so layout behavior can be tested
// in isolation.
func newTestUI() *UI {
	com := common.DefaultCommon(nil)

	ta := textarea.New()
	ta.SetStyles(com.Styles.Editor.Textarea)
	ta.ShowLineNumbers = false
	ta.CharLimit = -1
	ta.SetVirtualCursor(false)
	ta.DynamicHeight = true
	ta.MinHeight = TextareaMinHeight
	ta.MaxHeight = TextareaMaxHeight
	ta.Focus()

	u := &UI{
		com:         com,
		status:      NewStatus(com, nil),
		chat:        NewChat(com),
		leftSidebar: NewSessionsSidebar(com),
		textarea:    ta,
		attachments: attachments.New(
			attachments.NewRenderer(
				com.Styles.Attachments.Normal,
				com.Styles.Attachments.Deleting,
				com.Styles.Attachments.Image,
				com.Styles.Attachments.Text,
				com.Styles.Attachments.Skill,
			),
			attachments.Keymap{},
		),
		state:              uiChat,
		focus:              uiFocusEditor,
		width:              140,
		height:             45,
		leftSidebarWidth:   defaultLeftSidebarWidth,
		pendingPermissions: make(map[string]*permission.PermissionRequest),
		pendingQuestions:   make(map[string]*question.Request),
	}

	// The UI itself is the help keymap, so the status bar can only be built
	// once the model exists.
	u.status = NewStatus(com, u)

	return u
}

func TestUpdateLayoutAndSize_EditorGrowthShrinksChat(t *testing.T) {
	t.Parallel()

	// Baseline layout at min textarea height.
	u := newTestUI()
	u.updateLayoutAndSize()

	initialEditorHeight := u.layout.editor.Dy()
	initialChatHeight := u.layout.main.Dy()

	// Increase textarea content enough to trigger growth, then run the
	// same resize hook used in the real update path.
	prevHeight := u.textarea.Height()
	u.textarea.SetValue(strings.Repeat("line\n", 8))
	u.textarea.MoveToEnd()
	_ = u.handleTextareaHeightChange(prevHeight)

	if got := u.layout.editor.Dy(); got <= initialEditorHeight {
		t.Fatalf("expected editor to grow: got %d, want > %d", got, initialEditorHeight)
	}

	if got := u.layout.main.Dy(); got >= initialChatHeight {
		t.Fatalf("expected chat to shrink: got %d, want < %d", got, initialChatHeight)
	}
}

func TestHandleTextareaHeightChange_FollowModeStaysAtBottom(t *testing.T) {
	t.Parallel()

	// Use enough messages to make the chat scrollable so AtBottom/Follow
	// assertions are meaningful.
	u := newTestUI()

	msgs := make([]chat.MessageItem, 0, 60)
	for i := range 60 {
		msgs = append(msgs, testMessageItem{
			id:   "m-" + strconv.Itoa(i),
			text: "message " + strconv.Itoa(i),
		})
	}
	u.chat.SetMessages(msgs...)
	u.updateLayoutAndSize()

	// Enter follow mode and verify we're anchored at the bottom first.
	u.chat.ScrollToBottom()
	if !u.chat.AtBottom() {
		t.Fatal("expected chat to start at bottom")
	}

	// Grow the editor; follow mode should keep the chat pinned to the end
	// even as the chat viewport shrinks.
	prevHeight := u.textarea.Height()
	u.textarea.SetValue(strings.Repeat("line\n", 10))
	u.textarea.MoveToEnd()
	_ = u.handleTextareaHeightChange(prevHeight)

	if !u.chat.Follow() {
		t.Fatal("expected follow mode to remain enabled")
	}
	if !u.chat.AtBottom() {
		t.Fatal("expected chat to remain at bottom after editor resize in follow mode")
	}
}

func TestAutoExpandPillsIfReasonable(t *testing.T) {
	t.Parallel()

	t.Run("expands when terminal is tall enough and todos exist", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 50
		u.session = &session.Session{ID: "s1", Todos: []session.Todo{
			{Status: session.TodoStatusInProgress, Content: "do work"},
			{Status: session.TodoStatusPending, Content: "do more"},
		}}

		u.autoExpandPillsIfReasonable()

		if !u.pillsExpanded {
			t.Fatal("expected pillsExpanded to be true")
		}
		if u.focusedPillSection != pillSectionTodos {
			t.Fatalf("expected focusedPillSection to be pillSectionTodos, got %d", u.focusedPillSection)
		}
	})

	t.Run("does not expand when terminal is too short", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 30
		u.session = &session.Session{ID: "s1", Todos: []session.Todo{
			{Status: session.TodoStatusInProgress, Content: "do work"},
		}}

		u.autoExpandPillsIfReasonable()

		if u.pillsExpanded {
			t.Fatal("expected pillsExpanded to be false when terminal height is below threshold")
		}
	})

	t.Run("does not expand when all todos are completed", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 50
		u.session = &session.Session{ID: "s1", Todos: []session.Todo{
			{Status: session.TodoStatusCompleted, Content: "done"},
		}}

		u.autoExpandPillsIfReasonable()

		if u.pillsExpanded {
			t.Fatal("expected pillsExpanded to be false when all todos are completed")
		}
	})

	t.Run("does not expand when already expanded", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 50
		u.pillsExpanded = true
		u.session = &session.Session{ID: "s1", Todos: []session.Todo{
			{Status: session.TodoStatusInProgress, Content: "do work"},
		}}
		u.updateLayoutAndSize()

		u.autoExpandPillsIfReasonable()

		if !u.pillsExpanded {
			t.Fatal("expected pillsExpanded to stay true")
		}
	})

	t.Run("expands for prompt queue when no todos", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 50
		u.session = &session.Session{ID: "s1", Todos: []session.Todo{}}
		u.promptQueue = 2

		u.autoExpandPillsIfReasonable()

		if !u.pillsExpanded {
			t.Fatal("expected pillsExpanded to be true for prompt queue")
		}
		if u.focusedPillSection != pillSectionQueue {
			t.Fatalf("expected focusedPillSection to be pillSectionQueue, got %d", u.focusedPillSection)
		}
	})

	t.Run("does not expand when no session", func(t *testing.T) {
		t.Parallel()

		u := newTestUI()
		u.height = 50
		u.session = nil

		u.autoExpandPillsIfReasonable()

		if u.pillsExpanded {
			t.Fatal("expected pillsExpanded to be false when there is no session")
		}
	})
}

func TestGenerateLayout_MinimalModeUsesFullScreen(t *testing.T) {
	t.Parallel()

	const w, h = 140, 45

	normal := newTestUI()
	normal.isCompact = true
	normalLayout := normal.generateLayout(w, h)

	minimal := newTestUI()
	minimal.isCompact = true
	minimal.minimalMode = true
	minimalLayout := minimal.generateLayout(w, h)

	if normalLayout.header.Empty() {
		t.Fatal("expected normal compact layout to allocate a header")
	}
	if normalLayout.main.Min.X != 1 || normalLayout.main.Min.Y != 3 {
		t.Fatalf("expected normal content inset, got origin (%d,%d)", normalLayout.main.Min.X, normalLayout.main.Min.Y)
	}
	if !minimalLayout.header.Empty() {
		t.Fatalf("expected empty minimal header, got %v", minimalLayout.header)
	}
	if minimalLayout.main.Min.X != 0 || minimalLayout.main.Min.Y != 0 {
		t.Fatalf("expected minimal content at origin, got (%d,%d)", minimalLayout.main.Min.X, minimalLayout.main.Min.Y)
	}
	if minimalLayout.status.Max.Y != h {
		t.Fatalf("expected status on the last row, got max y %d", minimalLayout.status.Max.Y)
	}
	if minimalLayout.main.Dy() <= normalLayout.main.Dy() {
		t.Fatalf("expected minimal chat to be taller: minimal %d, normal %d", minimalLayout.main.Dy(), normalLayout.main.Dy())
	}
}

func TestGenerateLayout_MinimalModeIgnoresFullHelpHeight(t *testing.T) {
	t.Parallel()

	const w, h = 140, 45

	u := newTestUI()
	u.com.Workspace = &testWorkspace{}
	u.isCompact = true
	u.minimalMode = true
	u.status.ToggleHelp()
	if !u.status.ShowingAll() {
		t.Fatal("expected full help to be toggled on")
	}

	layout := u.generateLayout(w, h)
	if got := layout.status.Dy(); got != 1 {
		t.Fatalf("expected minimal status band height 1 with full help on, got %d", got)
	}

	// Non-minimal still expands for full help.
	normal := newTestUI()
	normal.com.Workspace = &testWorkspace{}
	normal.isCompact = true
	normal.status.ToggleHelp()
	normalLayout := normal.generateLayout(w, h)
	if normalLayout.status.Dy() <= 1 {
		t.Fatalf("expected non-minimal full help to reserve more than 1 row, got %d", normalLayout.status.Dy())
	}
}
