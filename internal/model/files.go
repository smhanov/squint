package model

import (
	"charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/ui"
)

// files.go renders the changed-file pane: one row per file with its
// name-status letter colored by kind (spec §7.5: A green, M yellow, D red,
// R/C blue).

// fileKey is one files-pane row's identity: the path plus, for the
// synthetic worktree row, the category it appears under. A path that
// changed on several sides (staged and unstaged) holds one key per
// occurrence, so each occurrence jumps to its own diff section. Commit
// rows carry wt=false and the zero category.
type fileKey struct {
	wt   bool
	cat  git.WtCategory
	path string
}

// filesRow is one row of the files pane: its composite key plus the
// file entry it renders.
type filesRow struct {
	key   fileKey
	entry git.FileEntry
}

// commitFileRows converts a commit's file entries into files-pane rows:
// the key is the path alone (wt=false), so commit views render exactly
// as before the worktree row existed.
func commitFileRows(files []git.FileEntry) []filesRow {
	rows := make([]filesRow, 0, len(files))
	for _, e := range files {
		rows = append(rows, filesRow{key: fileKey{path: e.Path}, entry: e})
	}
	return rows
}

// projectCommitFiles points the files pane at the last loaded commit's
// file list (the active projection for a commit selection).
func (a *App) projectCommitFiles() {
	a.files = a.commitFiles
}

// statusStyle maps a git name-status letter to its color.
func statusStyle(s byte) lipgloss.Style {
	switch s {
	case 'A':
		return ui.StyleAdd
	case 'M', 'T', 'B':
		return ui.StyleMod
	case 'D', 'U':
		return ui.StyleDel
	case 'R', 'C':
		return ui.StyleRename
	default:
		return lipgloss.NewStyle()
	}
}

// catMarkerStyle colors the worktree category marker: staged and
// untracked green, unstaged yellow, unmerged red.
func catMarkerStyle(c git.WtCategory) lipgloss.Style {
	switch c {
	case git.WtStaged, git.WtUntracked:
		return ui.StyleAdd
	case git.WtUnstaged:
		return ui.StyleMod
	default:
		return ui.StyleDel
	}
}

// fileRow renders one row of the file pane. Worktree rows prepend the
// category marker (S/W/?/U); renames and copies show "old → new" (spec
// §13); ASCII mode renders the arrow as ->. Submodule entries show
// "⋗ path @sha" ("> path @sha" in ASCII mode).
func fileRow(r filesRow, selected bool, width int, ascii bool) string {
	e := r.entry
	arrow := " → "
	if ascii {
		arrow = " -> "
	}
	path := e.Path
	if e.Orig != "" {
		path = e.Orig + arrow + e.Path
	}
	if e.Submodule != "" {
		glyph := "⋗"
		if ascii {
			glyph = ">"
		}
		path = glyph + " " + path + " @" + abbrev(e.Submodule)
	}
	marker := ""
	if r.key.wt {
		marker = r.key.cat.Marker() + " "
	}
	if room := width - len(marker) - 2; ansi.StringWidth(path) > room {
		path = ansi.Truncate(path, max(1, room), "…")
	}
	letter := string(e.Status)
	if selected {
		// As in commitRow: each segment — the category marker, the
		// letter, and the text — carries the selection attributes so
		// the highlight spans the whole row and the colored segments
		// keep their colors inside it.
		plain := " " + path
		if lipgloss.Width(marker)+lipgloss.Width(letter)+lipgloss.Width(plain) < width {
			plain = padTo(plain, width-lipgloss.Width(marker)-lipgloss.Width(letter))
		}
		head := ""
		if r.key.wt {
			head = segStyle(catMarkerStyle(r.key.cat), true, false).Render(r.key.cat.Marker()) + " "
		}
		return head + segStyle(statusStyle(e.Status), true, false).Render(letter) +
			ui.StyleReverse.Render(plain)
	}
	if r.key.wt {
		return catMarkerStyle(r.key.cat).Render(r.key.cat.Marker()) + " " +
			statusStyle(e.Status).Render(letter) + " " + path
	}
	return statusStyle(e.Status).Render(letter) + " " + path
}

// abbrev shortens a full object hash to the conventional 7 characters.
func abbrev(hash string) string {
	if len(hash) > 7 {
		return hash[:7]
	}
	return hash
}

// rebuildFilesLines renders every row and pins the cursor on screen.
func (a *App) rebuildFilesLines() {
	if !a.laidOut() {
		return
	}
	if a.filesStale() && len(a.files) == 0 {
		a.filesView.SetLines([]string{
			ui.StyleFaint.Render(a.spinner.View() + " loading files…"),
		})
		return
	}
	if a.filesErr != "" && len(a.files) == 0 {
		// The error itself lives in the modal overlay (spec §5).
		a.filesView.SetLines([]string{ui.StyleFaint.Render("unavailable — press r to retry")})
		return
	}
	width := a.lay.rightW - 2
	lines := make([]string, 0, len(a.files))
	for i := range a.files {
		lines = append(lines, fileRow(a.files[i], i == a.fileCursor, width, a.cfg.ASCII))
	}
	a.filesView.SetLines(lines)
	if len(lines) > 0 {
		a.filesView.EnsureVisible(a.fileCursor)
	}
}

// filesKey handles the files pane keys (spec §10.3).
func (a App) filesKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "j", "down", "]":
		a.moveFile(1)
	case "k", "up", "[":
		a.moveFile(-1)
	case "enter":
		if a.fileCursor < len(a.files) {
			// Jump the detail pane to this file's first hunk and move
			// focus with it (spec §10.3: focus diff at file, FR-4).
			// The jump targets the row's composite key: a path that
			// appears in more than one worktree category reaches the
			// occurrence the cursor is on.
			a.detail.scrollToFile(a.files[a.fileCursor].key)
			a.setFocus(focusDetail)
		}
	}
	return a, nil
}

// moveFile moves the file cursor by delta rows.
func (a *App) moveFile(delta int) {
	if len(a.files) == 0 {
		return
	}
	a.fileCursor = clamp(a.fileCursor+delta, 0, len(a.files)-1)
	a.rebuildFilesLines()
}
