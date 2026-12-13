package model

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/proto"
)

func scheduledOverviews() []proto.WorkspaceOverview {
	return []proto.WorkspaceOverview{{
		Root:     "/proj/a",
		Attached: true,
		Sessions: []proto.SessionOverview{
			{ID: "read", Title: "Read", UpdatedAt: 100},
			{ID: "unread", Title: "Unread", Unread: true, UpdatedAt: 90},
			{ID: "sched", Title: "Sched", Scheduled: true, Unread: true, UpdatedAt: 80},
			{ID: "busysched", Title: "BusySched", IsBusy: true, Scheduled: true, UpdatedAt: 70},
			{ID: "busy", Title: "Busy", IsBusy: true, UpdatedAt: 60},
			{ID: "blocked", Title: "Blocked", IsBusy: true, Scheduled: true, UpdatedAt: 50},
		},
	}}
}

func inboxSections(s *SessionsSidebar) map[string][]string {
	out := map[string][]string{}
	var cur string
	for _, r := range s.rows {
		switch r.kind {
		case sidebarRowSection:
			cur = r.label
		case sidebarRowSession:
			out[cur] = append(out[cur], s.overviews[r.wsIdx].Sessions[r.sessIdx].ID)
		}
	}
	return out
}

func TestSidebar_InboxScheduledSection(t *testing.T) {
	t.Parallel()
	s := newTestSidebar(t)
	s.SetPendingSessions(map[string]bool{"blocked": true})
	s.SetOverviews(scheduledOverviews())
	s.ToggleInbox()

	var labels []string
	for _, r := range s.rows {
		if r.kind == sidebarRowSection {
			labels = append(labels, r.label)
		}
	}
	require.Equal(t, []string{"Blocked", "Running", "Scheduled", "Unread", "Read"}, labels)
	sec := inboxSections(s)
	require.Equal(t, []string{"blocked"}, sec["Blocked"])
	require.Equal(t, []string{"busysched", "busy"}, sec["Running"], "running overrides scheduled")
	require.Equal(t, []string{"sched"}, sec["Scheduled"], "scheduled overrides unread")
	require.Equal(t, []string{"unread"}, sec["Unread"])
	require.Equal(t, []string{"read"}, sec["Read"])
}

func TestSidebar_SortScheduledTier(t *testing.T) {
	t.Parallel()
	s := newTestSidebar(t)
	s.SetOverviews(scheduledOverviews())
	var ids []string
	for _, sess := range s.overviews[0].Sessions {
		ids = append(ids, sess.ID)
	}
	require.Equal(t, []string{"busysched", "busy", "blocked", "sched", "unread", "read"}, ids)
}

func TestSidebar_ScheduledCountsAndDot(t *testing.T) {
	t.Parallel()
	s := newTestSidebar(t)
	s.SetOverviews(scheduledOverviews())
	c := s.SessionCounts()
	require.Equal(t, 1, c.Ready, "a scheduled unread session is not ready")
	require.Equal(t, 3, c.Working)
	require.Equal(t, 6, c.Total)

	t.Run("dot", func(t *testing.T) {
		t.Parallel()
		sty := s.com.Styles
		sched := s.renderSessionRow(sty, proto.SessionOverview{ID: "x", Title: "x", Scheduled: true, Unread: true}, 30, false, false, false, "")
		require.Contains(t, sched, sty.Resource.ScheduledIcon.String())
		busy := s.renderSessionRow(sty, proto.SessionOverview{ID: "y", Title: "y", Scheduled: true, IsBusy: true}, 30, false, false, false, "")
		require.Contains(t, busy, sty.Resource.BusyIcon.String())
		require.NotContains(t, busy, sty.Resource.ScheduledIcon.String())
	})
}

func TestSessionReadyExcludesScheduled(t *testing.T) {
	t.Parallel()
	require.True(t, sessionReady(proto.SessionOverview{Unread: true}))
	require.False(t, sessionReady(proto.SessionOverview{Unread: true, Scheduled: true}))
	require.False(t, sessionReady(proto.SessionOverview{Unread: true, IsBusy: true}))
}

func TestSidebar_Backgrounded(t *testing.T) {
	t.Parallel()
	s := newTestSidebar(t)
	s.SetOverviews([]proto.WorkspaceOverview{{
		Root:     "/proj/a",
		Attached: true,
		Sessions: []proto.SessionOverview{
			{ID: "sched", Scheduled: true, UpdatedAt: 100},
			{ID: "bg", Backgrounded: true, Unread: true, Scheduled: true, UpdatedAt: 90},
			{ID: "busy", IsBusy: true, UpdatedAt: 80},
		},
	}})
	var ids []string
	for _, sess := range s.overviews[0].Sessions {
		ids = append(ids, sess.ID)
	}
	require.Equal(t, []string{"busy", "bg", "sched"}, ids)
	c := s.SessionCounts()
	require.Equal(t, 0, c.Ready, "a backgrounded unread session is not ready")
	require.Equal(t, 2, c.Working)

	s.ToggleInbox()
	sec := inboxSections(s)
	require.Equal(t, []string{"bg"}, sec["Backgrounded"], "backgrounded overrides scheduled and unread")
	require.Equal(t, []string{"busy"}, sec["Running"])
	require.False(t, sessionReady(proto.SessionOverview{Unread: true, Backgrounded: true}))
}
