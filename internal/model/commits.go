package model

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/ui"
)

// commits.go renders the commit list pane: a single vertical rail with a
// node glyph per commit, the abbreviated hash, a relative age, and the
// ellipsized subject (spec §7.1 left pane, FR-1).

// abbrevLen is the width reserved for the abbreviated commit hash.
const abbrevLen = 7

// relAge formats a commit timestamp relative to now, compact enough for a
// list column: now, Nm, Nh, Nd, Nw, Ny.
func relAge(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dw", int(d.Hours()/24/7))
	default:
		return fmt.Sprintf("%dy", int(d.Hours()/24/365))
	}
}

// commitRow renders one row of the commit list. Merge commits show ◆ and
// a (merge) marker; the HEAD row is bold with a (HEAD) marker; the
// selected row is reverse video (spec §7.5). Row state — selection and
// the HEAD emphasis — spans the whole row width.
func (a App) commitRow(c *git.Commit, selected bool, width int) string {
	glyph, gStyle := "●", ui.StyleDot
	marker := ""
	if c.Merge() {
		glyph, gStyle = "◆", ui.StyleMerge
		marker += " (merge)"
	}
	if a.cfg.ASCII {
		glyph = "*"
		if c.Merge() {
			glyph = "+"
		}
	}
	if c.IsHead {
		marker += " (HEAD)"
	}

	age := relAge(c.At, a.now())
	fixed := 1 + 1 + len(c.Abbrev) + 1 + 3 + 1 // glyph, hash, age columns
	subjW := width - fixed - lipgloss.Width(marker)
	if subjW < 0 {
		marker = ""
		subjW = width - fixed
	}
	subject := ansi.Truncate(c.Subject, max(0, subjW), "…")

	if selected {
		// The highlight must cover the whole row, so each segment — the
		// colored glyph included — carries the selection attributes of
		// its own. A single reverse style around the assembled row stops
		// at the glyph's embedded reset, highlighting the glyph only.
		// The text (and its trailing padding) forms the second segment.
		plain := " " + c.Abbrev + " " + padTo(age, 3) + " " + subject + marker
		if lipgloss.Width(glyph)+lipgloss.Width(plain) < width {
			plain = padTo(plain, width-lipgloss.Width(glyph))
		}
		return segStyle(gStyle, true, c.IsHead).Render(glyph) +
			segStyle(lipgloss.NewStyle(), true, c.IsHead).Render(plain)
	}

	if c.IsHead {
		// The HEAD emphasis is row state too, so it uses the same
		// two-segment assembly as the selection: a bold wrap around
		// the assembled row dies at the glyph's embedded reset,
		// leaving only the dot bold. The text (and its trailing
		// padding) forms the second segment.
		plain := " " + c.Abbrev + " " + padTo(age, 3) + " " + subject + marker
		if lipgloss.Width(glyph)+lipgloss.Width(plain) < width {
			plain = padTo(plain, width-lipgloss.Width(glyph))
		}
		return segStyle(gStyle, false, true).Render(glyph) +
			segStyle(lipgloss.NewStyle(), false, true).Render(plain)
	}

	row := gStyle.Render(glyph) + " " + c.Abbrev +
		" " + padTo(age, 3) + " " + subject + marker
	if lipgloss.Width(row) < width {
		row = padTo(row, width)
	}
	return row
}

// segStyle layers the row-state attributes onto one row segment's base
// style: reverse video when selected, bold when bold — composed when
// both apply. Selection and the HEAD emphasis are independent row
// states, so each segment carries whichever of the two it needs.
func segStyle(base lipgloss.Style, selected, bold bool) lipgloss.Style {
	if selected {
		base = base.Reverse(true)
	}
	if bold {
		base = base.Bold(true)
	}
	return base
}

// worktreeRow renders the synthetic "Uncommitted changes" row: a dirty
// glyph, the bold title, and no hash, age, subject, or marker of any
// kind — nothing is fabricated for it. When selected, the reverse
// highlight spans the whole row exactly as a commit row's does.
func (a App) worktreeRow(width int) string {
	glyph := "●"
	if a.cfg.ASCII {
		glyph = "#"
	}
	plain := " Uncommitted changes"
	if lipgloss.Width(glyph)+lipgloss.Width(plain) < width {
		plain = padTo(plain, width-lipgloss.Width(glyph))
	}
	selected := a.selKind == rowWorktree
	return segStyle(ui.StyleDirty, selected, true).Render(glyph) +
		segStyle(lipgloss.NewStyle(), selected, true).Render(plain)
}

// rebuildCommitsLines renders every row and pins the cursor on screen.
// The synthetic worktree row leads the list while it is visible; commit
// rows render exactly as before, and the commit selection highlight only
// applies while a commit is selected.
func (a *App) rebuildCommitsLines() {
	if !a.laidOut() {
		return
	}
	width := a.lay.leftW - 2
	if a.commitsErr != "" {
		// The error itself lives in the modal overlay (spec §5); the
		// pane keeps a quiet placeholder so it is not simply blank.
		a.commitsView.SetLines([]string{ui.StyleFaint.Render("unavailable — press r to retry")})
		return
	}
	lines := make([]string, 0, len(a.commits)+a.wtOffset())
	if a.wtVisible() {
		lines = append(lines, a.worktreeRow(width))
	}
	if a.commitsLoading && len(a.commits) == 0 {
		// First load: one spinner row instead of an empty list.
		lines = append(lines, ui.StyleFaint.Render(a.spinner.View()+" loading commits…"))
		a.commitsView.SetLines(lines)
		return
	}
	for i := range a.commits {
		lines = append(lines, a.commitRow(&a.commits[i], a.selKind == rowCommit && i == a.cursor, width))
	}
	a.commitsView.SetLines(lines)
	if len(lines) > 0 {
		a.commitsView.EnsureVisible(a.virtualRow())
	}
}

// commitsKey handles the commits pane keys (spec §10.2). Movement
// addresses virtual rows: the synthetic worktree row is row 0 while it
// is visible, so the same keys step across it and clamp at its edges.
func (a App) commitsKey(key string) (tea.Model, tea.Cmd) {
	v := max(a.commitsView.Height(), 1)
	switch key {
	case "j", "down":
		a.selectVirtual(a.virtualRow() + 1)
	case "k", "up":
		a.selectVirtual(a.virtualRow() - 1)
	case "ctrl+d":
		a.selectVirtual(a.virtualRow() + v/2)
	case "ctrl+u":
		a.selectVirtual(a.virtualRow() - v/2)
	case "ctrl+f", "pgdn":
		a.selectVirtual(a.virtualRow() + v)
	case "ctrl+b", "pgup":
		a.selectVirtual(a.virtualRow() - v)
	case "g":
		if a.pendingG {
			// Top of the list: the synthetic row when it is visible,
			// else the newest commit.
			a.selectVirtual(0)
		} else {
			a.pendingG = true
			return a, nil
		}
	case "G":
		// Bottom of the list: always the oldest commit — the synthetic
		// row is a top entry, never the bottom.
		a.selectVirtual(a.wtOffset() + len(a.commits) - 1)
	case "enter":
		a.setFocus(focusDetail)
		return a, nil
	case "d":
		// Since-diff (FR-10): everything from this commit's parent to
		// HEAD, one keypress.
		return a.toggleSince()
	case "p":
		// First-parent toggle for merge commits (FR-9).
		return a.toggleFirstParent()
	default:
		a.pendingG = false
		return a, nil
	}
	return a, a.startFanout()
}

// toggleSince switches the detail pane between the selected commit's own
// diff and the cumulative base..HEAD range. The root commit has no
// parent to diff against, so it explains itself in the status bar. The
// synthetic row has no commit to compare from: it explains itself too
// and issues no git command.
func (a *App) toggleSince() (tea.Model, tea.Cmd) {
	if a.selKind != rowCommit {
		a.hint = "since-diff compares a commit to HEAD — select a real commit"
		return *a, nil
	}
	if a.repo == nil || a.selectedHash == "" || a.cursor >= len(a.commits) {
		return *a, nil
	}
	commit := a.commits[a.cursor]
	if len(commit.Parents) == 0 {
		a.hint = "no parent: this is the root commit, there is nothing before it to diff"
		return *a, nil
	}
	a.detail.since.on = !a.detail.since.on
	a.detail.scrollX = 0
	if !a.detail.since.on {
		a.rebuildDetailLines()
		return *a, nil
	}
	a.detail.view.Top()
	a.detail.row = 0
	a.gen++ // kill any in-flight load for the previous view
	a.detail.dirtyOpts = true
	a.rebuildDetailLines()
	return *a, tea.Batch(a.loadSinceCmd(commit), a.spinKick())
}

// toggleFirstParent flips a merge commit between the combined diff and
// the first-parent diff, re-fetching files and diff (FR-9). Non-merges
// have nothing to toggle; the synthetic row is not a commit at all, so
// it explains itself in the status bar.
func (a *App) toggleFirstParent() (tea.Model, tea.Cmd) {
	if a.selKind != rowCommit {
		a.hint = "first-parent applies to merge commits, not the working tree"
		return *a, nil
	}
	if a.repo == nil || a.selectedHash == "" || a.cursor >= len(a.commits) {
		return *a, nil
	}
	if !a.commits[a.cursor].Merge() || a.detail.since.on {
		return *a, nil
	}
	a.firstParent = !a.firstParent
	a.gen++
	a.detail.dirtyOpts = true
	a.filesHash = "" // the file list changes with the merge mode
	a.rebuildFilesLines()
	a.rebuildDetailLines()
	return *a, tea.Batch(a.loadFilesCmd(a.commits[a.cursor]), a.loadDiffCmd(a.commits[a.cursor]), a.spinKick())
}

// padTo pads a (possibly styled) string with spaces to width cells.
func padTo(s string, width int) string {
	if w := lipgloss.Width(s); w < width {
		return s + strings.Repeat(" ", width-w)
	}
	return s
}
