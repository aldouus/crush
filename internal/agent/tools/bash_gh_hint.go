package tools

import "strings"

// gh (>= 2.105) detects agent callers via AI_AGENT, which Crush sets, and then
// prints a multi-line "gh event listen" discovery hint on stderr after
// commands like `gh pr view`, `gh pr create`, `gh api .../pulls/N` and
// `gh run view`. gh offers no opt-out, so the exact block is dropped here to
// keep it out of model context.
const ghListenHintSuffix = "use this instead of polling:"

func stripGHListenHint(s string) string {
	if !strings.Contains(s, ghListenHintSuffix) {
		return s
	}
	lines := strings.SplitAfter(s, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r\n")
		if !strings.HasPrefix(line, "hint: ") || !strings.HasSuffix(line, ghListenHintSuffix) ||
			i+1 >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "gh event listen ") {
			out = append(out, lines[i])
			continue
		}
		j := i + 1
		for j < len(lines) && (strings.HasPrefix(lines[j], "    gh event listen ") || strings.HasPrefix(lines[j], "  - ")) {
			j++
		}
		i = j - 1
	}
	return strings.Join(out, "")
}
