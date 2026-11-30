package model

import (
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/ui/util"
)

func TestStatusAlert_MinimalIsUnique(t *testing.T) {
	t.Parallel()

	s := NewStatus(newTestUI().com, nil)
	s.SetHideHelp(true)
	s.SetInfoMsg(util.NewInfoMsg("saved"))
	s.SetWidth(80)

	draw := func() string {
		scr := uv.NewScreenBuffer(80, 4)
		s.Draw(scr, uv.Rect(0, 0, 80, 4))
		return ansi.Strip(scr.Render())
	}

	s.SetMinimal(false)
	s.SetLine("", 0)
	normal := draw()

	s.SetMinimal(true)
	s.SetLine("model", 4)
	minimal := draw()

	normalRow := strings.Split(normal, "\n")[0]
	minimalRow := strings.Split(minimal, "\n")[3]
	require.Contains(t, normalRow, "saved")
	require.NotContains(t, strings.TrimRight(normalRow, " "), "model")
	require.True(t, strings.HasPrefix(minimalRow, "    "))
	require.Contains(t, minimalRow, "saved")
	require.NotContains(t, strings.Split(minimal, "\n")[0], "saved")
}
