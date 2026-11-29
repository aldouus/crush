package dialog

import (
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/schedule"
	"github.com/taigrr/crush/internal/ui/common"
	"github.com/taigrr/crush/internal/ui/list"
	"github.com/taigrr/crush/internal/ui/styles/themes"
)

func TestSchedulesListRendersJobs(t *testing.T) {
	t.Parallel()
	st := themes.CharmtonePantera()
	s := &Schedules{
		com: &common.Common{Styles: &st},
		jobs: []schedule.Job{
			{ID: "a", SessionID: "12345678abcd", WorkspaceRoot: "/x/proj", Prompt: "check ci", NextRun: time.Now().Add(time.Hour)},
			{ID: "b", SessionID: "87654321dcba", WorkspaceRoot: "/x/proj", Prompt: "daily report", Paused: true},
		},
		list: list.NewFilterableList(),
	}
	s.list.Focus()
	s.refreshItems()
	s.list.SetSize(80, 10)

	out := ansi.Strip(s.list.Render())
	require.Contains(t, out, "check ci")
	require.Contains(t, out, "daily report")
}
