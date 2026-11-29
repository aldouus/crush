package dialog

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/sahilm/fuzzy"
	"github.com/taigrr/crush/internal/schedule"
	"github.com/taigrr/crush/internal/ui/common"
	"github.com/taigrr/crush/internal/ui/list"
	"github.com/taigrr/crush/internal/ui/styles"
	"github.com/taigrr/crush/internal/ui/util"
)

// SchedulesID is the identifier for the scheduled wake-ups dialog.
const SchedulesID = "schedules"

// Schedules lists loop and cron wake-ups and lets the user pause or delete
// them.
type Schedules struct {
	com  *common.Common
	help help.Model
	list *list.FilterableList
	jobs []schedule.Job

	keyMap struct {
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Pause    key.Binding
		Delete   key.Binding
		Close    key.Binding
	}
}

var _ Dialog = (*Schedules)(nil)

// NewSchedules creates the scheduled wake-ups dialog.
func NewSchedules(com *common.Common) (*Schedules, error) {
	jobs, err := com.Workspace.ListSchedules(context.TODO())
	if err != nil {
		return nil, err
	}
	s := &Schedules{com: com, jobs: jobs}

	helpModel := help.New()
	helpModel.Styles = com.Styles.DialogHelpStyles()
	s.help = helpModel

	s.list = list.NewFilterableList()
	s.list.Focus()
	s.refreshItems()

	s.keyMap.Next = key.NewBinding(key.WithKeys("down", "ctrl+n"), key.WithHelp("↓", "next"))
	s.keyMap.Previous = key.NewBinding(key.WithKeys("up", "ctrl+p"), key.WithHelp("↑", "previous"))
	s.keyMap.UpDown = key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "navigate"))
	s.keyMap.Pause = key.NewBinding(key.WithKeys("space", "ctrl+s"), key.WithHelp("space", "pause/resume"))
	s.keyMap.Delete = key.NewBinding(key.WithKeys("ctrl+x", "delete"), key.WithHelp("ctrl+x", "delete"))
	closeKey := CloseKey
	closeKey.SetHelp("esc", "close")
	s.keyMap.Close = closeKey
	return s, nil
}

func (s *Schedules) refreshItems() {
	items := make([]list.FilterableItem, len(s.jobs))
	for i, j := range s.jobs {
		items[i] = &scheduleItem{Versioned: list.NewVersioned(), t: s.com.Styles, job: j}
	}
	selected := s.list.Selected()
	s.list.SetItems(items...)
	s.list.SetFilter("")
	if len(items) > 0 {
		s.list.SetSelected(min(max(selected, 0), len(items)-1))
	}
}

// ID implements Dialog.
func (s *Schedules) ID() string { return SchedulesID }

// HandleMsg implements Dialog.
func (s *Schedules) HandleMsg(msg tea.Msg) Action {
	keyMsg, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	switch {
	case key.Matches(keyMsg, s.keyMap.Close):
		return ActionClose{}
	case key.Matches(keyMsg, s.keyMap.Previous):
		selectPrevWrap(s.list)
	case key.Matches(keyMsg, s.keyMap.Next):
		selectNextWrap(s.list)
	case key.Matches(keyMsg, s.keyMap.Delete):
		idx := s.list.Selected()
		if idx < 0 || idx >= len(s.jobs) {
			return nil
		}
		id := s.jobs[idx].ID
		s.jobs = append(s.jobs[:idx:idx], s.jobs[idx+1:]...)
		s.refreshItems()
		ws := s.com.Workspace
		return ActionCmd{Cmd: func() tea.Msg {
			if err := ws.DeleteSchedule(context.Background(), id); err != nil {
				return util.NewErrorMsg(err)
			}
			return util.NewInfoMsg("Deleted scheduled wake-up " + id)
		}}
	case key.Matches(keyMsg, s.keyMap.Pause):
		idx := s.list.Selected()
		if idx < 0 || idx >= len(s.jobs) {
			return nil
		}
		s.jobs[idx].Paused = !s.jobs[idx].Paused
		id, paused := s.jobs[idx].ID, s.jobs[idx].Paused
		s.refreshItems()
		ws := s.com.Workspace
		return ActionCmd{Cmd: func() tea.Msg {
			if err := ws.SetSchedulePaused(context.Background(), id, paused); err != nil {
				return util.NewErrorMsg(err)
			}
			return nil
		}}
	}
	return nil
}

// Draw implements Dialog.
func (s *Schedules) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := s.com.Styles
	width := max(0, min(defaultDialogMaxWidth+20, area.Dx()-t.Dialog.View.GetHorizontalBorderSize()))
	height := max(0, min(defaultDialogHeight, area.Dy()-t.Dialog.View.GetVerticalBorderSize()))
	innerWidth := width - t.Dialog.View.GetHorizontalFrameSize()

	s.list.SetSize(innerWidth, height-listDialogChromeHeight(t))
	s.help.SetWidth(innerWidth)

	rc := NewRenderContext(t, width)
	rc.Title = "Scheduled Wake-ups"
	if len(s.jobs) == 0 {
		rc.TitleInfo = "None scheduled"
	} else {
		rc.TitleInfo = fmt.Sprintf("%d entries", len(s.jobs))
	}
	rc.AddPart(t.Dialog.List.Height(s.list.Height()).Render(s.list.Render()))
	rc.Help = s.help.View(s)
	DrawCenter(scr, area, rc.Render())
	return nil
}

// ShortHelp implements help.KeyMap.
func (s *Schedules) ShortHelp() []key.Binding {
	return []key.Binding{s.keyMap.UpDown, s.keyMap.Pause, s.keyMap.Delete, s.keyMap.Close}
}

// FullHelp implements help.KeyMap.
func (s *Schedules) FullHelp() [][]key.Binding {
	return [][]key.Binding{
		{s.keyMap.Next, s.keyMap.Previous},
		{s.keyMap.Pause, s.keyMap.Delete, s.keyMap.Close},
	}
}

type scheduleItem struct {
	*list.Versioned
	t       *styles.Styles
	job     schedule.Job
	m       fuzzy.Match
	cache   map[int]string
	focused bool
}

var _ ListItem = &scheduleItem{Versioned: list.NewVersioned()}

func (i *scheduleItem) Filter() string { return i.job.Prompt }
func (i *scheduleItem) Finished() bool { return true }
func (i *scheduleItem) ID() string     { return i.job.ID }

func (i *scheduleItem) SetMatch(m fuzzy.Match) {
	i.cache = nil
	i.m = m
	i.Bump()
}

func (i *scheduleItem) SetFocused(focused bool) {
	if i.focused != focused {
		i.cache = nil
		i.focused = focused
		i.Bump()
	}
}

// scheduleTitle renders "[workspace/session] prompt".
func scheduleTitle(j schedule.Job) string {
	sid := j.SessionID
	if len(sid) > 8 {
		sid = sid[:8]
	}
	prompt, _, _ := strings.Cut(strings.TrimSpace(j.Prompt), "\n")
	return fmt.Sprintf("%s/%s  %s", filepath.Base(j.WorkspaceRoot), sid, prompt)
}

// scheduleInfo renders the schedule description and next run.
func scheduleInfo(j schedule.Job, now time.Time) string {
	state := "paused"
	if !j.Paused {
		state = "next " + j.NextRun.Local().Format("Jan 2 15:04")
		if d := j.NextRun.Sub(now); d > 0 && d < 24*time.Hour {
			state = "in " + d.Round(time.Second).String()
		}
	}
	return j.Describe() + " · " + state
}

func (i *scheduleItem) Render(width int) string {
	st := ListItemStyles{
		ItemBlurred:     i.t.Dialog.NormalItem,
		ItemFocused:     i.t.Dialog.SelectedItem,
		InfoTextBlurred: i.t.Dialog.ListItem.InfoBlurred,
		InfoTextFocused: i.t.Dialog.ListItem.InfoFocused,
	}
	return renderItem(st, scheduleTitle(i.job), scheduleInfo(i.job, time.Now()), i.focused, width, i.cache, &i.m)
}
