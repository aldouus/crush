// Package logo renders a Crush wordmark in a stylized way.
package logo

import (
	"fmt"
	"image/color"
	"math/rand/v2"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/taigrr/crush/internal/ui/styles"
)

// letterform represents a letterform. It can be stretched horizontally by
// a given amount via the boolean argument.
type letterform func(bool) string

const diag = `╱`

// Opts are the options for rendering the Crush title art.
type Opts struct {
	FieldColor   color.Color // diagonal lines
	TitleColorA  color.Color // left gradient ramp point
	TitleColorB  color.Color // right gradient ramp point
	CharmColor   color.Color // Charm™ text color
	VersionColor color.Color // version text color
	Width        int         // width of the rendered logo, used for truncation
	Hyper        bool        // whether it is Crush or Hypercrush

	// Edition, when non-empty, is centered within the top diagonal banner
	// row, interrupting the field. It is colored with the title gradient
	// reversed (TitleColorB -> TitleColorA). Plain puts it after the
	// wordmark instead.
	Edition string

	// Version is the build label Plain appends after the wordmark. Render
	// takes the version as its own argument.
	Version string

	// When true, stretch a random letterform on each render. Has no effect in
	// compact mode. Mainly for testing. In production you will want to cache
	// the stretched letterform to keep the logo from jittering on resize.
	Unstable bool
}

// fieldRow renders a single row of diagonal field characters of the given
// width. When o.Edition is set and fits, the edition label is centered in
// the row using the title gradient reversed (TitleColorB -> TitleColorA),
// interrupting the diagonal banner. Otherwise a plain diagonal row is
// returned.
func fieldRow(base lipgloss.Style, o Opts, width int) string {
	fg := func(c color.Color, s string) string {
		return lipgloss.NewStyle().Foreground(c).Render(s)
	}
	if o.Edition == "" || width <= 0 {
		return fg(o.FieldColor, strings.Repeat(diag, max(0, width)))
	}
	label := " " + o.Edition + " "
	labelWidth := lipgloss.Width(label)
	if labelWidth >= width {
		return fg(o.FieldColor, strings.Repeat(diag, width))
	}
	left := (width - labelWidth) / 2
	right := width - labelWidth - left
	styledLabel := styles.ApplyForegroundGrad(base, label, o.TitleColorB, o.TitleColorA)
	return fg(o.FieldColor, strings.Repeat(diag, left)) +
		styledLabel +
		fg(o.FieldColor, strings.Repeat(diag, right))
}

// Render renders the Crush logo. Set the argument to true to render the narrow
// version, intended for use in a sidebar.
//
// The compact argument determines whether it renders compact for the sidebar
// or wider for the main pane.
func Render(base lipgloss.Style, version string, compact bool, o Opts) string {
	fg := func(c color.Color, s string) string {
		return lipgloss.NewStyle().Foreground(c).Render(s)
	}

	// Title.
	const spacing = 1
	var hyperLetterforms []letterform
	if o.Hyper {
		hyperLetterforms = []letterform{
			LetterH,
			LetterYAlt,
			LetterP,
			LetterE,
			LetterR,
		}
	}
	crushLetterforms := []letterform{
		LetterC,
		LetterR,
		LetterU,
		LetterSAlt,
		LetterH,
	}
	if o.Hyper && !compact {
		crushLetterforms = append(hyperLetterforms, crushLetterforms...)
	}

	stretchIndex := -1 // -1 means no stretching.
	if !compact && !o.Unstable {
		// Always stretch the same letterform, which is picked once at random.
		stretchIndex = cachedRandN(len(crushLetterforms))
	} else if !compact && o.Unstable {
		// Stretch a random letterform on every render.
		stretchIndex = rand.IntN(len(crushLetterforms))
	}
	crush := renderWord(spacing, stretchIndex, crushLetterforms...)
	if o.Hyper && compact {
		crush = renderWord(spacing, stretchIndex, hyperLetterforms...) + "\n" + crush
	}
	crushWidth := lipgloss.Width(crush)
	b := new(strings.Builder)
	for r := range strings.SplitSeq(crush, "\n") {
		fmt.Fprintln(b, styles.ApplyForegroundGrad(base, r, o.TitleColorA, o.TitleColorB))
	}
	crushLetterformsStyled := b.String() // styled letterforms only, no meta row

	// Compact (sidebar) layout:
	// - one field row of diagonals
	// - styled letterforms (3 rows)
	// - version string (replaces the bottom diagonals)
	// Charm™ is removed and the top duplicate field row is dropped to
	// reclaim two rows of sidebar height for the cwd display.
	if compact {
		field := fieldRow(base, o, crushWidth)
		versionStr := ansi.Truncate(version, crushWidth, "…")
		versionRow := fg(o.VersionColor, versionStr)
		crush = strings.TrimSpace(crushLetterformsStyled)
		return strings.Join([]string{field, crush, versionRow, ""}, "\n")
	}

	// Wide layout retains the Charm™ + version meta row above the letterforms.
	charm := "Charm™"
	if !o.Hyper {
		charm = " " + charm
	}
	maxVersionWidth := crushWidth - lipgloss.Width(charm) - 1
	version = ansi.Truncate(version, maxVersionWidth, "…")
	gap := max(0, crushWidth-lipgloss.Width(charm)-lipgloss.Width(version))
	metaRow := fg(o.CharmColor, charm) + strings.Repeat(" ", gap) + fg(o.VersionColor, version)
	crush = strings.TrimSpace(metaRow + "\n" + crushLetterformsStyled)

	fieldHeight := lipgloss.Height(crush)

	// Left field.
	const leftWidth = 6
	leftFieldRow := fg(o.FieldColor, strings.Repeat(diag, leftWidth))
	leftField := new(strings.Builder)
	for range fieldHeight {
		fmt.Fprintln(leftField, leftFieldRow)
	}

	// Right field.
	rightWidth := max(15, o.Width-crushWidth-leftWidth-2) // 2 for the gap.
	const stepDownAt = 0
	rightField := new(strings.Builder)
	for i := range fieldHeight {
		width := rightWidth
		if i >= stepDownAt {
			width = rightWidth - (i - stepDownAt)
		}
		// Interrupt the top row of the right diagonal banner with the
		// centered edition label; remaining rows stay plain diagonals.
		if i == 0 {
			fmt.Fprint(rightField, fieldRow(base, o, width), "\n")
			continue
		}
		fmt.Fprint(rightField, fg(o.FieldColor, strings.Repeat(diag, width)), "\n")
	}

	// Return the wide version.
	const hGap = " "
	logo := lipgloss.JoinHorizontal(lipgloss.Top, leftField.String(), hGap, crush, hGap, rightField.String())
	if o.Width > 0 {
		// Truncate the logo to the specified width.
		lines := strings.Split(logo, "\n")
		for i, line := range lines {
			lines[i] = ansi.Truncate(line, o.Width, "")
		}
		logo = strings.Join(lines, "\n")
	}
	return logo
}

// Plain renders the word "crush" (or "hypercrush" when o.Hyper) as a single
// gradient line. No letterforms, diagonal field, or Charm™ line. The
// version and edition ride the same line when they fit, so a narrow
// sidebar still shows which build this is.
func Plain(base lipgloss.Style, o Opts) string {
	name := "crush"
	if o.Hyper {
		name = "hypercrush"
	}
	out := styles.ApplyBoldForegroundGrad(base, name, o.TitleColorA, o.TitleColorB)
	meta := plainMeta(o)
	if meta != "" && (o.Width <= 0 || lipgloss.Width(out)+1+lipgloss.Width(meta) <= o.Width) {
		out += " " + meta
	}
	if o.Width > 0 {
		out = ansi.Truncate(out, o.Width, "")
	}
	return out
}

// plainMeta is the edition and version that follow the wordmark, edition
// in the reversed title gradient and version in its own color.
func plainMeta(o Opts) string {
	var parts []string
	if o.Edition != "" {
		parts = append(parts, styles.ApplyForegroundGrad(lipgloss.NewStyle(), o.Edition, o.TitleColorB, o.TitleColorA))
	}
	if o.Version != "" {
		parts = append(parts, lipgloss.NewStyle().Foreground(o.VersionColor).Render(o.Version))
	}
	return strings.Join(parts, " ")
}

// SmallRender renders a smaller version of the Crush logo, suitable for
// smaller windows or sidebar usage.
func SmallRender(t *styles.Styles, width int, o Opts) string {
	name := "Crush"
	if o.Hyper {
		name = "HYPERCRUSH"
	}
	charm := "Charm™"
	if !o.Hyper {
		charm = " " + charm
	}
	title := t.Logo.SmallCharm.Render(charm)
	title = fmt.Sprintf("%s %s", title, styles.ApplyBoldForegroundGrad(t.Logo.GradCanvas, name, t.Logo.SmallGradFromColor, t.Logo.SmallGradToColor))
	remainingWidth := width - lipgloss.Width(title) - 1 // 1 for the space after the name
	if remainingWidth > 0 {
		lines := strings.Repeat("╱", remainingWidth)
		title = fmt.Sprintf("%s %s", title, t.Logo.SmallDiagonals.Render(lines))
	}
	return title
}
