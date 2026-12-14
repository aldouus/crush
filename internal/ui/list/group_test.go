package list

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type groupItem struct {
	*Versioned
	body string
	key  string
}

func newGroupItem(body, key string) *groupItem {
	return &groupItem{Versioned: NewVersioned(), body: body, key: key}
}

func (g *groupItem) Render(int) string { return g.body }
func (g *groupItem) GroupKey() string  { return g.key }
func (g *groupItem) Finished() bool    { return true }

func TestList_GroupedItemsShareNoGap(t *testing.T) {
	t.Parallel()
	l := NewList(
		newGroupItem("a", ""),
		newGroupItem("t1", "tools"),
		newGroupItem("t2", "tools"),
		newGroupItem("b", ""),
	)
	l.SetGap(1)
	l.SetSize(10, 20)

	require.Equal(t, 6, l.TotalHeight())
	require.Equal(t, "a\n\nt1\nt2\n\nb", strings.TrimRight(l.Render(), "\n "))
}

func TestList_UngroupedGapsUnchanged(t *testing.T) {
	t.Parallel()
	l := NewList(newGroupItem("a", ""), newGroupItem("b", ""), newGroupItem("c", ""))
	l.SetGap(1)
	l.SetSize(10, 20)

	require.Equal(t, 5, l.TotalHeight())
	require.Equal(t, "a\n\nb\n\nc", strings.TrimRight(l.Render(), "\n "))
}

func TestList_ScrollAcrossGroupedItems(t *testing.T) {
	t.Parallel()
	l := NewList(
		newGroupItem("t1", "tools"),
		newGroupItem("t2", "tools"),
		newGroupItem("b", ""),
	)
	l.SetGap(1)
	l.SetSize(10, 2)

	l.ScrollBy(1)
	idx, line := l.ScrollPosition()
	require.Equal(t, 1, idx)
	require.Equal(t, 0, line)

	l.ScrollBy(-1)
	idx, line = l.ScrollPosition()
	require.Equal(t, 0, idx)
	require.Equal(t, 0, line)
}
