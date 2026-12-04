package model

import (
	"sort"

	tea "charm.land/bubbletea/v2"

	"github.com/smhanov/squint/internal/diff"
	"github.com/smhanov/squint/internal/git"
)

// worktree.go is the synthetic "Uncommitted changes" history row: its
// projections into the files pane and the detail pane, the selection
// reconciliation against the row's presence, and the handlers for the
// worktree snapshot and the periodic change poll. All git and file I/O
// happens in the tea.Cmds defined in msgs.go; nothing here blocks.

// wtCategories is the fixed display order of the worktree categories.
var wtCategories = []git.WtCategory{
	git.WtStaged, git.WtUnstaged, git.WtUntracked, git.WtUnmerged,
}

// reconcileWorktreeRow aligns the selection with the worktree row's
// presence after a data arrival (list reload, poll, or snapshot):
//
//   - the row vanished and the selection sat on it — an external commit
//     or cleanup cleared the tree — fall back to the first real commit,
//     or to nothing when the list is empty;
//   - the row is visible and the selection is neither on it nor manual —
//     an initially dirty start, in either arrival order of list and
//     poll — the row takes the selection.
//
// A manual commit selection is never stolen, and a manual row selection
// is kept for as long as the row remains visible.
func (a *App) reconcileWorktreeRow() {
	if !a.wtVisible() && a.selKind == rowWorktree {
		if len(a.commits) > 0 {
			// The row vanished under the selection (the tree was
			// committed or cleaned): fall back to the first real
			// commit, re-pointing the panes at its cached or freshly
			// fetched content. The fallback is not a user action, so
			// a re-dirtied tree may steal the selection again.
			a.selectCommitAt(0)
			a.selManual = false
		} else {
			// No commits at all (filtered-empty or unborn): nothing to
			// fall back to; the panes clear with the selection.
			a.selManual = false
			a.selKind = rowNone
			a.selectedHash = ""
			a.resetSelectionScoped()
			a.detail.reset()
			a.files = nil
			a.filesHash = ""
			a.fileCursor = 0
			a.rebuildFilesLines()
			a.rebuildDetailLines()
		}
		return
	}
	if a.wtVisible() && a.selKind != rowWorktree && !a.selManual {
		a.selectWorktree()
	}
}

// projectWorktreeFiles builds the files-pane projection for the
// synthetic row: one row per status entry, in the fixed category order
// (staged, unstaged, untracked, unmerged) and sorted by raw path within
// a category. A path that changed on several sides appears once per
// category; each occurrence is a distinct, individually selectable row.
func (a *App) projectWorktreeFiles() {
	rows := make([]filesRow, 0, len(a.wtEntries))
	for _, cat := range wtCategories {
		var group []git.WtEntry
		for i := range a.wtEntries {
			if a.wtEntries[i].Cat == cat {
				group = append(group, a.wtEntries[i])
			}
		}
		sort.Slice(group, func(i, j int) bool { return group[i].Path < group[j].Path })
		for i := range group {
			e := group[i]
			rows = append(rows, filesRow{
				key:   fileKey{wt: true, cat: cat, path: e.Path},
				entry: git.FileEntry{Status: e.Letter(), Path: e.Path, Orig: e.Orig},
			})
		}
	}
	a.files = rows
}

// wtFile is one file's diff section within a worktree category group.
type wtFile struct {
	key fileKey
	fd  diff.FileDiff
}

// wtSection is one category group of the worktree detail view, in the
// fixed display order, carrying only the files it has.
type wtSection struct {
	cat   git.WtCategory
	files []wtFile
}

// applyWorktreeDetail builds the detail pane's category groups from the
// last snapshot: every status entry is matched against its category's
// diff sections, and an entry with no usable patch gets an explicit
// placeholder instead of a silent omission.
func (a *App) applyWorktreeDetail() {
	sections := make([]wtSection, 0, len(wtCategories))
	for _, cat := range wtCategories {
		var sec wtSection
		sec.cat = cat
		for i := range a.wtEntries {
			e := a.wtEntries[i]
			if e.Cat != cat {
				continue
			}
			fd := a.wtDiffFor(cat, e)
			sec.files = append(sec.files, wtFile{
				key: fileKey{wt: true, cat: cat, path: e.Path},
				fd:  fd,
			})
		}
		if len(sec.files) > 0 {
			sections = append(sections, sec)
		}
	}
	a.detail.wt = sections
}

// wtDiffFor resolves one status entry's diff section from the snapshot.
// Staged and unstaged entries match on exact path and rename source; an
// unmerged entry shows the worktree-side conflict diff when git offers
// one, otherwise the placeholder that says the conflict is unresolved;
// untracked entries match on path alone.
//
// While the snapshot is pending — the first load, or a reload in flight —
// an entry with no section yet gets a "loading…" note instead of the
// settled "no … available" placeholder, so it agrees with the pane's
// "loading uncommitted changes…" line. The pending predicate is the same
// one that line uses (detailStale for the row).
func (a *App) wtDiffFor(cat git.WtCategory, e git.WtEntry) diff.FileDiff {
	var set []diff.FileDiff
	switch cat {
	case git.WtStaged:
		set = a.wtContent.Staged
	case git.WtUnstaged, git.WtUnmerged:
		// The unstaged patch carries the worktree-side view of
		// unmerged paths as combined (diff --cc) sections.
		set = a.wtContent.Unstaged
	case git.WtUntracked:
		set = a.wtContent.Untracked
	}
	if fd, ok := matchDiff(set, e.Path, e.Orig); ok {
		return fd
	}
	switch cat {
	case git.WtUnmerged:
		return diff.FileDiff{Path: e.Path, Note: "Unmerged — resolve conflict to view staged changes"}
	}
	if !a.wtLoaded || a.wtLoading {
		if cat == git.WtUntracked {
			return diff.FileDiff{Path: e.Path, Note: "loading…"}
		}
		return diff.FileDiff{Path: e.Path, OldPath: e.Orig, Note: "loading…"}
	}
	switch cat {
	case git.WtStaged:
		return diff.FileDiff{Path: e.Path, OldPath: e.Orig, Note: "no staged patch available"}
	case git.WtUnstaged:
		return diff.FileDiff{Path: e.Path, OldPath: e.Orig, Note: "no unstaged patch available"}
	default:
		return diff.FileDiff{Path: e.Path, Note: "no untracked content available"}
	}
}

// matchDiff finds the section for a path and its rename source in a
// category's diff set; the rename source must agree exactly, so a path
// that appears in more than one category never picks up another
// category's section.
func matchDiff(set []diff.FileDiff, path, orig string) (diff.FileDiff, bool) {
	for _, fd := range set {
		if fd.Path == path && fd.OldPath == orig {
			return fd, true
		}
	}
	return diff.FileDiff{}, false
}

// worktreeSnapshot applies a landed worktree read. The result is guarded
// by the request generation, the selection kind it was requested for,
// and the viewer-options fingerprint it was taken under; anything else
// is stale and drops. Files and detail apply atomically from the one
// consistent read.
func (a App) worktreeSnapshot(msg worktreeSnapshotMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.gen || msg.sel != a.selKind || msg.opts != a.optsFingerprint() {
		return a, nil // stale: the selection, options, or generation moved
	}
	a.wtLoading = false
	if msg.err != nil {
		// A failed read never equates to a clean tree: the last
		// entries, fingerprint, and content stay exactly as they
		// were, the modal overlay carries the error and offers r,
		// and the poll keeps checking.
		a.fail("worktree", msg.err)
		return a, a.armWorktreePoll()
	}
	a.wtEntries = msg.entries
	a.wtFP = msg.fp
	a.succeed("worktree")
	a.wtContent = msg.set
	a.wtLoaded = true
	a.wtOptsFP = msg.opts
	a.detail.dirtyOpts = false
	if a.selKind == rowWorktree {
		// The entries moved since the last projection (a file was
		// created, staged, or deleted while the view was open): the
		// files pane re-projects from the fresh read.
		a.projectWorktreeFiles()
	}
	a.applyWorktreeDetail()
	// The worktree may have moved while the snapshot was being read
	// (the final status read is authoritative): reconcile the
	// selection against the entries it actually carries.
	a.reconcileWorktreeRow()
	a.rebuildFilesLines()
	a.rebuildDetailLines()
	a.rebuildCommitsLines()
	cmd := a.armWorktreePoll()
	if a.selKind == rowCommit {
		// A fallback from a vanished row needs the commit's panes
		// filled; startFanout no-ops when the cache is fresh.
		if f := a.startFanout(); f != nil {
			cmd = tea.Batch(cmd, f)
		}
	}
	return a, cmd
}

// worktreePoll applies one landed change check. The poll re-arms itself
// in every branch: single-flight, no gaps, no overlap. A changed
// fingerprint on the selected view schedules the generation-guarded
// snapshot refresh; an unchanged poll touches nothing, so it never
// resets the selection or churns the display.
func (a App) worktreePoll(msg worktreePollMsg) (tea.Model, tea.Cmd) {
	a.wtPollArmed = false
	if msg.seq != a.globalSeq {
		// A refresh moved the sequence while this poll was in flight:
		// its result describes the old state. The refresh's own arm
		// was shadowed by this in-flight poll, so this landing re-arms
		// the check for the new state.
		return a, a.armWorktreePoll()
	}
	if msg.err != nil {
		// A failed poll is silent (a read failure is not a clean
		// tree); the next interval re-checks and r stays available.
		return a, a.armWorktreePoll()
	}
	if a.wtFP == "" {
		// First check since start. A clean result just adopts the
		// fingerprint baseline; a dirty one is the row's first
		// appearance.
		if len(msg.entries) == 0 {
			a.wtFP = msg.fp
			return a, a.armWorktreePoll()
		}
	} else if msg.fp == a.wtFP {
		// Unchanged: no selection change, no rebuild, no reload.
		return a, a.armWorktreePoll()
	}
	a.wtEntries = msg.entries
	a.wtFP = msg.fp
	a.reconcileWorktreeRow()
	a.rebuildCommitsLines()
	a.applyState()
	cmd := a.armWorktreePoll()
	switch {
	case a.selKind == rowWorktree && a.wtLoaded && a.wtOptsFP == a.optsFingerprint():
		// The selected view's content moved: a generation-guarded
		// re-read. The old snapshot stays on screen with its loading
		// state until the new one lands.
		a.gen++
		cmd = tea.Batch(cmd, a.loadWorktreeCmd(), a.spinKick())
	case a.selKind == rowWorktree && a.needsFanout():
		// First appearance of the row under the selection: load its
		// content.
		cmd = tea.Batch(cmd, a.loadWorktreeCmd(), a.spinKick())
	case a.selKind == rowCommit:
		// The row vanished and the selection fell back to a commit:
		// fill that commit's panes if its content is not already
		// loaded and cached.
		if f := a.startFanout(); f != nil {
			cmd = tea.Batch(cmd, f)
		}
	default:
	}
	return a, cmd
}
