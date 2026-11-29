package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const ghHintBlock = "hint: if you need to wait for this pull request to be reviewed, merged, or closed before continuing, use this instead of polling:\n" +
	"    gh event listen --resource https://github.com/o/r/pull/1 --event com.github.pull_request.review.submitted.v1,com.github.pull_request.state.changed.v1\n" +
	"  - It prints the first event as a JSON line on stdout and exits; run it again to wait for the next one.\n" +
	"  - Add `--timeout` to stop waiting after a while, for example `--timeout 30m`; it then exits with status 8.\n" +
	"  - Events carry no details; read the pull request to see what changed.\n" +
	"  - It misses changes made before it starts, so read the pull request once it is running.\n" +
	"  - See `gh event listen --help` for other event types.\n" +
	"  - Event subscriptions are in preview and may not be enabled for your account.\n"

func TestStripGHListenHint(t *testing.T) {
	t.Parallel()
	require.Equal(t, "", stripGHListenHint(ghHintBlock))
	require.Equal(t, "before\nafter\n", stripGHListenHint("before\n"+ghHintBlock+"after\n"))
	other := "hint: something else\n  - keep me\n"
	require.Equal(t, other, stripGHListenHint(other))
	noCmd := "hint: x, use this instead of polling:\n  - keep\n"
	require.Equal(t, noCmd, stripGHListenHint(noCmd))
}

func TestFormatOutputStripsGHHint(t *testing.T) {
	t.Parallel()
	out := formatOutput("title: x\n", ghHintBlock, nil)
	require.NotContains(t, out, "gh event listen")
	require.Contains(t, out, "title: x")
}
