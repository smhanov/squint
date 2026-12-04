package model

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/smhanov/squint/internal/diff"
	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/watch"
)

// msgs.go defines the async messages and the tea.Cmd constructors that
// produce them. Every git read happens here — Update never blocks. Every
// message carries the generation captured at request time; Update drops
// messages whose generation is stale (spec §5.1 stale-result guard).

// commitsLoadedMsg carries the (bounded) commit list.
type commitsLoadedMsg struct {
	commits []git.Commit
	err     error
	gen     int
}

// filesLoadedMsg carries the changed files of one commit, identified by
// hash as well as generation.
type filesLoadedMsg struct {
	hash  string
	files []git.FileEntry
	err   error
	gen   int
}

// diffLoadedMsg carries the parsed diff of one commit.
type diffLoadedMsg struct {
	hash  string
	diffs []diff.FileDiff
	err   error
	gen   int
}

// sinceLoadedMsg carries the cumulative base..HEAD diff (FR-10) plus its
// commit count for the banner.
type sinceLoadedMsg struct {
	hash  string // the selection whose since-range was read
	base  string // range base (the selected commit's first parent)
	count int    // commits in base..HEAD; -1 when the count failed
	diffs []diff.FileDiff
	err   error
	gen   int
}

// statusLoadedMsg carries the HEAD state for the status bar.
type statusLoadedMsg struct {
	status git.RepoStatus
	err    error
	gen    int
}

// worktreeSnapshotMsg is one full worktree read: the status entries, the
// categorized diff sections, and the fingerprint of the final status read.
// gen guards the request generation; sel and opts guard the selection and
// the viewer options the snapshot was taken under (spec: a snapshot's
// captured selection + options + generation guard every result).
type worktreeSnapshotMsg struct {
	gen     int
	sel     rowKind
	opts    string // optsFingerprint at request time
	entries []git.WtEntry
	set     git.WtSectionSet
	fp      string
	err     error
}

// worktreePollMsg is the lightweight periodic check: one status read and
// one fingerprint, no diffs. A changed fingerprint is the trigger for a
// full WorktreeSnapshot.
type worktreePollMsg struct {
	seq     int // globalSeq captured when the poll was armed
	entries []git.WtEntry
	fp      string
	err     error
}

// tickMsg re-renders relative ages; it carries no generation because it
// changes no selection state.
type tickMsg struct{ At time.Time }

// tickCmd arms the next 30-second relative-age refresh.
func tickCmd() tea.Cmd {
	return tea.Tick(tickInterval, func(time.Time) tea.Msg {
		return tickMsg{At: time.Now()}
	})
}

// watchCmd drains the repository watcher: one blocked receive per
// external change, surfaced as a watch.UpdateMsg (spec §6.4).
func watchCmd(w *watch.Watcher) tea.Cmd {
	return func() tea.Msg {
		<-w.C()
		return watch.UpdateMsg{}
	}
}

// loadCommitsCmd reads the bounded commit list. It captures the repository
// handle, options, and the global sequence at call time.
func (a App) loadCommitsCmd() tea.Cmd {
	if a.repo == nil {
		return nil
	}
	repo := a.repo
	seq := a.globalSeq
	opts := git.LogOpts{
		N:        a.cfg.N,
		Since:    a.cfg.Since,
		RevRange: a.cfg.RevRange,
		Paths:    a.cfg.Paths,
	}
	return func() tea.Msg {
		ctx := context.Background() // the git runner applies its own timeout
		commits, err := git.ListCommits(ctx, repo, opts)
		return commitsLoadedMsg{commits: commits, err: err, gen: seq}
	}
}

// loadStatusCmd reads the HEAD state.
func (a App) loadStatusCmd() tea.Cmd {
	if a.repo == nil {
		return nil
	}
	repo := a.repo
	seq := a.globalSeq
	return func() tea.Msg {
		ctx := context.Background()
		st, err := git.Status(ctx, repo)
		return statusLoadedMsg{status: st, err: err, gen: seq}
	}
}

// mergeMode resolves how merge commits are shown for the current
// selection state.
func (a App) mergeMode() git.MergeMode {
	if a.firstParent {
		return git.MergeFirstParent
	}
	return git.MergeCombined
}

// diffOpts assembles the raw diff tuning shared by every diff loader.
func (a App) diffOpts() git.DiffOpts {
	return git.DiffOpts{
		IgnoreWhitespace: a.detail.ignoreWS,
		Context:          a.detail.context,
		FirstParent:      a.firstParent,
		WordDiff:         a.detail.wordDiff,
	}
}

// parseDiff selects the parser matching the word-diff option.
func (a App) parseDiff(raw []byte) []diff.FileDiff {
	if a.detail.wordDiff {
		return diff.ParseWordDiff(raw)
	}
	return diff.ParseUnified(raw)
}

// loadFilesCmd reads the changed files of commit, honoring the merge
// first-parent toggle.
func (a App) loadFilesCmd(commit git.Commit) tea.Cmd {
	if a.repo == nil || commit.Hash == "" {
		return nil
	}
	repo := a.repo
	gen := a.gen
	mode := a.mergeMode()
	return func() tea.Msg {
		ctx := context.Background()
		files, err := git.FilesFor(ctx, repo, commit, mode)
		return filesLoadedMsg{hash: commit.Hash, files: files, err: err, gen: gen}
	}
}

// loadDiffCmd reads and parses the diff of commit with the detail pane's
// current viewer options.
func (a App) loadDiffCmd(commit git.Commit) tea.Cmd {
	if a.repo == nil || commit.Hash == "" {
		return nil
	}
	repo := a.repo
	gen := a.gen
	opts := a.diffOpts()
	parse := a.parseDiff
	return func() tea.Msg {
		ctx := context.Background()
		raw, err := git.DiffFor(ctx, repo, commit, opts)
		if err != nil {
			return diffLoadedMsg{hash: commit.Hash, err: err, gen: gen}
		}
		diffs := parse(raw)
		// One batched tree lookup sizes the binary files for the
		// detail pane's [binary · size] marker.
		var binary []string
		for _, fd := range diffs {
			if fd.Binary {
				binary = append(binary, fd.Path)
			}
		}
		if info, err := git.TreeInfo(ctx, repo, commit, binary); err == nil {
			for i := range diffs {
				if diffs[i].Binary {
					diffs[i].Size = info[diffs[i].Path].Size
				}
			}
		}
		return diffLoadedMsg{hash: commit.Hash, diffs: diffs, gen: gen}
	}
}

// loadSinceCmd reads the cumulative diff from commit's first parent to
// HEAD (FR-10) together with the commit count for the banner. The root
// commit has no parent; callers guard with a status-bar hint instead.
func (a App) loadSinceCmd(commit git.Commit) tea.Cmd {
	if a.repo == nil || commit.Hash == "" || len(commit.Parents) == 0 {
		return nil
	}
	repo := a.repo
	gen := a.gen
	base := commit.Parents[0]
	opts := a.diffOpts()
	parse := a.parseDiff
	return func() tea.Msg {
		ctx := context.Background()
		count, countErr := git.CountCommits(ctx, repo, base, "HEAD")
		raw, err := git.RangeDiff(ctx, repo, base, "HEAD", opts)
		if err != nil {
			return sinceLoadedMsg{hash: commit.Hash, base: base, count: -1, err: err, gen: gen}
		}
		n := -1
		if countErr == nil {
			n = count
		}
		return sinceLoadedMsg{hash: commit.Hash, base: base, count: n, diffs: parse(raw), gen: gen}
	}
}

// optsFingerprint identifies the viewer options that change git's output
// (whitespace, context, first-parent, word-diff). A worktree snapshot is
// valid only for the options it was taken under; a different fingerprint
// is a refetch.
func (a App) optsFingerprint() string {
	d := a.diffOpts()
	return fmt.Sprintf("ws=%t ctx=%d fp=%t wd=%t", d.IgnoreWhitespace, d.Context, d.FirstParent, d.WordDiff)
}

// loadWorktreeCmd reads the full worktree view — status entries,
// categorized diff sections, and a change fingerprint — under the viewer
// options in force now. Pointer receiver: the loading flag must survive
// into the model the returned command is attributed to.
func (a *App) loadWorktreeCmd() tea.Cmd {
	if a.repo == nil {
		return nil
	}
	repo := a.repo
	paths := a.cfg.Paths
	opts := a.diffOpts()
	gen := a.gen
	sel := a.selKind
	optFP := a.optsFingerprint()
	a.wtLoading = true
	a.wtLoadGen, a.wtLoadSel, a.wtLoadOpts = gen, sel, optFP
	return func() tea.Msg {
		ctx := context.Background()
		entries, set, fp, err := git.WorktreeSnapshot(ctx, repo, opts, paths)
		return worktreeSnapshotMsg{gen: gen, sel: sel, opts: optFP, entries: entries, set: set, fp: fp, err: err}
	}
}

// wtInFlight reports whether a snapshot read of the current state is
// already on its way: taken under the generation, selection, and options
// in force now, so worktreeSnapshot will accept it when it lands. That
// read is the synthetic row's fan-out; a second one would race it, and
// the older read landing last could pair stale content with a fresh
// fingerprint. A read taken under a generation, selection, or options
// that have since moved is already stale — it drops on landing — and
// does not count, so whatever staled it must still issue its own read.
func (a *App) wtInFlight() bool {
	return a.wtLoading && a.wtLoadGen == a.gen &&
		a.wtLoadSel == a.selKind && a.wtLoadOpts == a.optsFingerprint()
}

// armWorktreePoll arms the next single-flight change check: after the
// interval it reads status once and fingerprints the worktree, no diffs.
// Only one poll is in flight at a time; each landed message re-arms the
// next. A refresh that moves globalSeq invalidates the in-flight poll,
// whose landing re-arms a fresh one.
func (a *App) armWorktreePoll() tea.Cmd {
	if a.repo == nil || a.wtPollArmed {
		return nil
	}
	a.wtPollArmed = true
	repo := a.repo
	paths := a.cfg.Paths
	seq := a.globalSeq
	return tea.Tick(worktreePollInterval, func(time.Time) tea.Msg {
		ctx := context.Background()
		entries, fp, err := git.WorktreePoll(ctx, repo, paths)
		return worktreePollMsg{seq: seq, entries: entries, fp: fp, err: err}
	})
}

// kickWorktreePoll issues the first change check immediately instead of
// waiting for the interval, so an initially dirty worktree selects the
// synthetic row on the first painted frame. It shares the poll's
// single-flight flag, generation stamp, and message shape; Init uses it
// once, and every later check re-arms through armWorktreePoll.
func (a *App) kickWorktreePoll() tea.Cmd {
	if a.repo == nil || a.wtPollArmed {
		return nil
	}
	a.wtPollArmed = true
	repo := a.repo
	paths := a.cfg.Paths
	seq := a.globalSeq
	return func() tea.Msg {
		ctx := context.Background()
		entries, fp, err := git.WorktreePoll(ctx, repo, paths)
		return worktreePollMsg{seq: seq, entries: entries, fp: fp, err: err}
	}
}

// spinKick re-arms the spinner animation chain. The chain stops itself as
// soon as nothing is loading, so it costs nothing while the UI is idle.
func (a App) spinKick() tea.Cmd {
	if a.cfg.NoAnimations || !a.anyLoading() {
		return nil
	}
	return a.spinner.Tick
}

// anyLoading reports whether any pane is waiting on git.
func (a App) anyLoading() bool {
	return a.commitsLoading || a.statusLoading || a.wtLoading || a.filesStale() || a.detailStale()
}

// filesStale reports whether the file list shown belongs to the current
// selection. Staleness is derived, never stored: an in-flight load keeps
// the pane in its loading state until a matching message lands.
func (a App) filesStale() bool {
	switch a.selKind {
	case rowWorktree:
		return a.wtLoading || !a.wtLoaded
	case rowCommit:
		return a.selectedHash != "" && a.filesHash != a.selectedHash
	default:
		return false
	}
}

// detailStale reports whether the content shown belongs to the current
// selection under the current viewer options, in either mode.
func (a App) detailStale() bool {
	switch a.selKind {
	case rowWorktree:
		return a.wtLoading || !a.wtLoaded
	case rowCommit:
		if a.selectedHash == "" {
			return false
		}
		if a.detail.since.on {
			return a.detail.since.forHash != a.selectedHash || a.detail.dirtyOpts
		}
		return a.detail.hash != a.selectedHash || a.detail.dirtyOpts
	default:
		return false
	}
}
