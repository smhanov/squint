// Package model holds the Bubble Tea models that make up the squint
// interface. The root model owns focus routing, layout sizing, the
// selected commit hash, and the generation counter that guards every
// asynchronous git result (spec §5.1).
package model

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/ui"
	"github.com/smhanov/squint/internal/watch"
)

// minWidth and minHeight are the smallest usable terminal dimensions.
const (
	minWidth  = 80
	minHeight = 24
	// statusRows is the height of the status bar at the bottom.
	statusRows = 2
)

// tickInterval is how often relative ages recompute (spec §5.1: pure view,
// timestamps re-render on a tick). Tests may shorten it.
var tickInterval = 30 * time.Second

// state is the current phase of the interface.
type state int

const (
	stateNoSize    state = iota // before a usable terminal size is known
	stateOK                     // repository with commits: three panes
	stateEmptyRepo              // repository without commits
	stateNoMatch                // filters matched no commits and the tree is clean
	stateTooSmall               // terminal below the minimum size
)

// rowKind identifies what the commit-list selection refers to.
type rowKind int

const (
	rowNone     rowKind = iota // nothing selected
	rowWorktree                // the synthetic "Uncommitted changes" row
	rowCommit                  // a real commit, tracked by selectedHash
)

// worktreePollInterval is the cadence of the single-flight worktree change
// check. It runs independently of the git-metadata watcher (spec §9) and is
// short enough to satisfy the two-interval freshness bound.
var worktreePollInterval = 2 * time.Second

// paneLayout is the derived geometry of the three panes; all values are
// outer sizes including borders.
type paneLayout struct {
	leftW, rightW             int
	commitsH, filesH, detailH int
}

// defaultSplitRatio is the 50/50 pane split (spec §7.1). Divider drags
// adjust it for the session only.
const defaultSplitRatio = 0.5

// layoutFor derives the pane geometry for a terminal size. It reports
// false when the terminal is below the minimum (spec §7.1: 80×24).
func layoutFor(width, height int) (paneLayout, bool) {
	if width < minWidth || height < minHeight {
		return paneLayout{}, false
	}
	h := height - statusRows // rows available to the panes
	leftW := width / 2       // left pane defaults to 50% width
	filesH := clamp(h/3, 4, 10)
	return paneLayout{
		leftW:    leftW,
		rightW:   width - leftW,
		commitsH: h,
		filesH:   filesH,
		detailH:  h - filesH,
	}, true
}

func clamp(v, lo, hi int) int { return min(hi, max(lo, v)) }

// Config carries the CLI settings the interface needs.
type Config struct {
	// RepoName is the base name of the discovered repository root.
	RepoName string
	// HasCommits is false when the repository has no commits yet.
	HasCommits bool
	// Repo is the discovered repository; git reads run against it. When
	// nil (placeholder/test setups) no git commands are issued.
	Repo *git.Repo
	// N is the bounded history window (git.DefaultLogN when unset).
	N int
	// Since restricts history by date (git --since syntax).
	Since string
	// RevRange is an optional revision range such as main..feature.
	RevRange string
	// Paths restricts history to these pathspecs.
	Paths []string
	// SideBySide starts the diff viewer in side-by-side mode.
	SideBySide bool
	// NoMouse disables mouse capture.
	NoMouse bool
	// ASCII requests ASCII-only fallback rendering.
	ASCII bool
	// Watch starts the repository watcher (spec §6.4): external commits
	// trigger a generation-guarded refresh. Tests leave it off so no
	// background goroutine runs.
	Watch bool
	// Now overrides the wall clock; tests pin it for deterministic ages.
	Now func() time.Time
	// NoAnimations disables the re-render tick and the spinner animation
	// chain. Tests set it so no timer command is ever armed; frames stay
	// hermetic and the spinner freezes on its first frame.
	NoAnimations bool
}

// App is the root model. The selected commit is tracked by hash, never by
// index, so reloads can re-derive the cursor (spec §5.1 cursor stability).
type App struct {
	cfg   Config
	repo  *git.Repo
	state state

	width, height int
	lay           paneLayout

	// gen increments on every selection change, refresh, and diff-option
	// refetch; async file/diff messages that arrive with an older
	// generation are dropped (spec §5.1 stale-result guard). The commit
	// list and status loads are repo-global, not selection-scoped, so
	// they carry globalSeq instead: refreshing bumps globalSeq without
	// invalidating the selection, and moving the selection never drops a
	// pending list result.
	gen       int
	globalSeq int

	// Commit list state.
	commits           []git.Commit
	commitIndex       map[string]int // hash → list position, rebuilt per load
	selectedHash      string
	selKind           rowKind // what selectedHash (or the synthetic row) refers to
	selManual         bool    // selection came from a key/mouse action, not auto
	cursor            int
	commitsLoading    bool
	commitsLoadedOnce bool
	commitsErr        string
	errOverlay        string // non-empty: the error overlay is up (spec §5)
	errFrom           string // pane that raised the overlay
	commitsView       ui.Scroller

	// nowFn is the wall clock; tests pin it for deterministic ages.
	nowFn func() time.Time

	// Files pane state. files is the active view's projection: the
	// selected commit's changed files, or the worktree's category-tagged
	// entries when the synthetic row is selected.
	filesHash   string     // hash the loaded commit file list belongs to
	commitFiles []filesRow // last commit's file list (filesLoadedMsg)
	files       []filesRow // active-view projection shown in the pane
	fileCursor  int
	filesErr    string
	filesView   ui.Scroller

	// Worktree state: the synthetic "Uncommitted changes" row.
	//
	// wtEntries is the last pathspec-scoped status read; the row is
	// visible when it is non-empty. wtContent and wtFP come from a full
	// WorktreeSnapshot taken under the viewer options in force at load
	// time (wtOptsFP); a poll whose fingerprint disagrees with wtFP is a
	// change worth a guarded reload.
	wtEntries []git.WtEntry
	wtContent git.WtSectionSet
	wtFP      string
	wtOptsFP  string
	wtLoading bool
	wtLoaded  bool
	// wtLoadGen, wtLoadSel, and wtLoadOpts identify the snapshot read in
	// flight — the generation, selection, and options fingerprint it was
	// taken under — so wtInFlight can tell a read that still describes
	// the current state from one a refresh or option change has staled.
	wtLoadGen   int
	wtLoadSel   rowKind
	wtLoadOpts  string
	wtPollArmed bool

	// Detail pane state (message + diff).
	detail detailPane

	// Status bar state.
	status           git.RepoStatus
	statusLoading    bool
	statusLoadedOnce bool

	focus    paneFocus
	help     bool
	pendingG bool // first "g" of the gg top sequence

	// splitRatio is the left/right width ratio (0–1). Divider drags set
	// it; session-only, reset to 50/50 by every program start (§7.1).
	splitRatio float64
	// zoom renders only the focused pane full-screen (z, FR-16).
	zoom bool
	// dragging is true between a divider press and its release.
	dragging bool
	// lastClick is the previous commit-row click, for double-click
	// detection (≡ enter, spec §11).
	lastClick clickRecord
	// hint is a transient status-bar message (e.g. the root-commit
	// since-diff explanation); cleared by the next input.
	hint string
	// firstParent shows merge commits against their first parent
	// instead of the combined diff (p, FR-9). Reset per selection.
	firstParent bool

	// watcher reports external repository changes; nil when watching is
	// disabled or there is no repository.
	watcher *watch.Watcher

	spinner spinner.Model
}

// New returns the root model for the given configuration.
func New(cfg Config) App {
	if cfg.N <= 0 {
		cfg.N = git.DefaultLogN
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	sp := spinner.New()
	if cfg.ASCII {
		sp.Spinner = spinner.Line
	} else {
		sp.Spinner = spinner.MiniDot
	}
	a := App{
		cfg:         cfg,
		repo:        cfg.Repo,
		state:       stateNoSize,
		nowFn:       now,
		spinner:     sp,
		commitIndex: map[string]int{},
		commitsView: ui.NewScroller(),
		filesView:   ui.NewScroller(),
		detail:      newDetailPane(),
		splitRatio:  defaultSplitRatio,
	}
	if cfg.SideBySide {
		a.detail.sideBySide = true
		a.detail.wrap = wrapWord // word wrap reads best in this mode
	}
	if cfg.Repo != nil {
		// First loads start with Init; the flags only drive the spinners.
		a.commitsLoading = true
		a.statusLoading = true
	}
	if cfg.Watch && cfg.Repo != nil {
		a.watcher = watch.New(cfg.Repo.GitDir)
		a.watcher.Start(cfg.Repo.GitDir, cfg.Repo.CommonDir())
	}
	return a
}

// Init starts the commit-list and status loads, issues the first
// worktree change check immediately and re-arms it on the interval
// afterwards, and starts the watcher drain when watching is on. The
// 30-second re-render tick and the spinner animation arm on the first
// window-size message.
func (a App) Init() tea.Cmd {
	if a.repo == nil {
		return nil
	}
	cmds := []tea.Cmd{a.loadCommitsCmd(), a.loadStatusCmd()}
	if p := a.kickWorktreePoll(); p != nil {
		cmds = append(cmds, p)
	}
	if a.watcher != nil {
		cmds = append(cmds, watchCmd(a.watcher))
	}
	return tea.Batch(cmds...)
}

// ExitCode reports the process exit code implied by the final state:
// 1 when quitting from the too-small error screen, 0 otherwise (spec
// §8, NFR-8).
func (a App) ExitCode() int {
	if a.state == stateTooSmall {
		return 1
	}
	return 0
}

// Update implements tea.Model.
func (a App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return a.updateWindowSize(msg)

	case tea.KeyPressMsg:
		return a.updateKey(msg)

	case commitsLoadedMsg:
		return a.commitsLoaded(msg)

	case filesLoadedMsg:
		return a.filesLoaded(msg)

	case diffLoadedMsg:
		return a.diffLoaded(msg)

	case sinceLoadedMsg:
		return a.sinceLoaded(msg)

	case statusLoadedMsg:
		return a.statusLoaded(msg)

	case worktreeSnapshotMsg:
		return a.worktreeSnapshot(msg)

	case worktreePollMsg:
		return a.worktreePoll(msg)

	case watch.UpdateMsg:
		// The repository changed under us (spec §6.4): reload list and
		// status through the same guarded path as a manual refresh, then
		// keep draining the watcher.
		m, cmd := a.refresh()
		app := m.(App)
		if app.watcher != nil {
			cmd = tea.Batch(cmd, watchCmd(app.watcher))
		}
		return app, cmd

	case tickMsg:
		a.rebuildCommitsLines() // relative ages
		a.rebuildDetailLines()
		if a.cfg.NoAnimations {
			return a, nil // tests: never arm a timer command
		}
		return a, tickCmd()

	case spinner.TickMsg:
		if !a.anyLoading() || a.cfg.NoAnimations {
			return a, nil // nothing in flight: let the animation chain die
		}
		sm, cmd := a.spinner.Update(msg)
		a.spinner = sm
		return a, cmd
	}
	// Mouse messages last: the v2 runtime delivers several distinct
	// types, all matched in one place.
	if m, cmd, handled := a.updateMouse(msg); handled {
		return m, cmd
	}
	return a, nil
}

func (a App) updateWindowSize(msg tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	first := a.state == stateNoSize
	a.width, a.height = msg.Width, msg.Height
	if a.width <= 0 || a.height <= 0 {
		// The very first size report can be zero-sized; render nothing
		// rather than a broken frame.
		a.state = stateNoSize
		return a, nil
	}
	a.applyState()
	a.relayout()
	if first && a.repo != nil && !a.cfg.NoAnimations {
		return a, tea.Batch(tickCmd(), a.spinner.Tick)
	}
	return a, nil
}

// hasCommitsLive reports whether the repository has commits, from the live
// status read once it has landed (an unborn HEAD reports an empty OID);
// until then the startup Config.HasCommits is the prior.
func (a App) hasCommitsLive() bool {
	if a.statusLoadedOnce {
		return a.status.OID != ""
	}
	return a.cfg.HasCommits
}

// wtVisible reports whether the synthetic uncommitted row is shown: the
// pathspec-scoped status read found at least one change.
func (a App) wtVisible() bool { return len(a.wtEntries) > 0 }

// wtOffset is the number of synthetic rows above the commit list (0 or 1):
// the display row of commit i is i + wtOffset.
func (a App) wtOffset() int {
	if a.wtVisible() {
		return 1
	}
	return 0
}

// applyState recomputes the coarse state from size, the live repository
// status, and the worktree row. An unborn (or filtered-empty) repository
// with a dirty worktree still gets the three-pane view around the row; a
// clean one keeps "No commits yet", and a filtered-empty one with
// commits but no matching history gets its own state.
func (a *App) applyState() {
	switch {
	case a.width <= 0 || a.height <= 0:
		a.state = stateNoSize
	case a.width < minWidth || a.height < minHeight:
		a.state = stateTooSmall
	case a.hasCommitsLive():
		if a.commitsLoadedOnce && len(a.commits) == 0 && !a.wtVisible() {
			a.state = stateNoMatch // filters matched nothing, tree clean
		} else {
			a.state = stateOK
		}
	case a.statusLoadedOnce:
		if a.wtVisible() {
			a.state = stateOK // dirty unborn repo: the row carries the panes
		} else {
			a.state = stateEmptyRepo
		}
	default:
		// The live status has not landed: use the startup prior.
		if a.cfg.HasCommits {
			a.state = stateOK
		} else {
			a.state = stateEmptyRepo
		}
	}
}

// laidOut reports whether pane geometry is known (a usable size arrived).
// Only the left pane width is checked: a zoomed files/detail view sets
// rightW to zero while remaining fully laid out.
func (a App) laidOut() bool { return a.lay.leftW > 0 && a.lay.commitsH > 0 }

// relayout derives pane geometry and rebuilds every pane's rendered lines
// for the new widths. Rendering happens here, in Update, so View stays
// pure (spec §5.1). The split ratio and the zoom mode apply here too.
func (a *App) relayout() {
	lay, ok := layoutForRatio(a.width, a.height, a.splitRatio)
	a.lay = lay
	if !ok {
		return
	}
	a.commitsView.SetWidth(lay.leftW - 2)
	a.commitsView.SetHeight(lay.commitsH - 2)
	switch {
	case a.zoom && a.focus == focusFiles:
		// Files pane zoomed full-screen (FR-16).
		lay.filesH, lay.detailH = lay.commitsH, 0
		a.lay = lay
		a.filesView.SetWidth(a.width - 2)
		a.filesView.SetHeight(lay.commitsH - 2)
	case a.zoom && a.focus == focusDetail:
		// Detail pane zoomed full-screen.
		lay.filesH, lay.detailH = 0, lay.commitsH
		a.lay = lay
		a.detail.view.SetWidth(a.width - 2)
		a.detail.view.SetHeight(lay.commitsH - 2)
	case a.zoom:
		// Commits pane zoomed full-screen.
		lay.leftW, lay.rightW = a.width, 0
		a.lay = lay
		a.commitsView.SetWidth(a.width - 2)
	default:
		a.filesView.SetWidth(lay.rightW - 2)
		a.filesView.SetHeight(lay.filesH - 2)
		a.detail.view.SetWidth(lay.rightW - 2)
		a.detail.view.SetHeight(lay.detailH - 2)
	}
	a.rebuildCommitsLines()
	a.rebuildFilesLines()
	a.rebuildDetailLines()
}

// setFocus moves the focus ring, re-deriving the zoomed layout so the
// zoomed pane follows the focus (FR-16).
func (a *App) setFocus(f paneFocus) {
	if a.focus == f {
		return
	}
	a.focus = f
	if a.zoom {
		a.relayout()
	}
}

// updateKey routes one keystroke: globals first, then the focused pane.
func (a App) updateKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	a.hint = "" // any input dismisses a transient hint
	// Global keys (spec §10.1) work in every pane, state, and overlay.
	switch key {
	case "q", "ctrl+c":
		return a, tea.Batch(a.closeWatch(), func() tea.Msg { return tea.Quit() })
	case "?":
		a.help = !a.help
		return a, nil
	case "esc":
		a.help = false
		a.pendingG = false
		return a, nil
	case "z":
		// Zoom the focused pane full-screen (FR-16).
		if a.state != stateOK {
			return a, nil
		}
		a.zoom = !a.zoom
		a.relayout()
		return a, nil
	case "y":
		return a, a.copyHash(false)
	case "Y":
		return a, a.copyHash(true)
	}
	if a.errOverlay != "" {
		// The error overlay (spec §5) is modal to the panes: any other
		// key dismisses it; r then re-runs the failed load.
		a.errOverlay, a.errFrom = "", ""
		return a, nil
	}
	if a.help {
		return a, nil
	}
	if key == "r" && a.repo != nil {
		// Manual refresh re-reads the list, the status, and the
		// worktree check. It is a global key (spec §10.1): available
		// in every repository state, so a filtered-empty or unborn
		// view re-arms after external changes.
		return a.refresh()
	}
	if a.state != stateOK {
		return a, nil
	}

	switch key {
	case "tab", "shift+tab":
		a.setFocus(a.focus.cycle(key == "shift+tab"))
		return a, nil
	}
	if f, ok := focusDirect(key); ok {
		a.setFocus(f)
		return a, nil
	}

	switch a.focus {
	case focusCommits:
		return a.commitsKey(key)
	case focusFiles:
		return a.filesKey(key)
	default:
		return a.detailKey(key)
	}
}

// closeWatch releases the repository watcher when the program exits.
func (a App) closeWatch() tea.Cmd {
	if a.watcher == nil {
		return nil
	}
	w := a.watcher
	return func() tea.Msg {
		w.Close()
		return nil
	}
}

// refresh re-runs the commit list and status loads. The selection survives
// by hash: after the list lands, the cursor re-derives from selectedHash
// (spec §5.1, FR-12). Stale pane data is re-fetched, and a diff refetch
// left dirty by an in-flight viewer option change is re-issued too,
// because its message was dropped when the generation moved. The selected
// worktree view is live, so r always re-reads it; the change poll stays
// armed across the refresh.
func (a App) refresh() (tea.Model, tea.Cmd) {
	if a.repo == nil {
		return a, nil
	}
	a.gen++
	a.globalSeq++
	a.commitsLoading = true
	a.statusLoading = true
	cmds := []tea.Cmd{a.loadCommitsCmd(), a.loadStatusCmd()}
	switch a.selKind {
	case rowWorktree:
		// The generation bump above staled any read already in flight
		// (worktreeSnapshot drops it on landing), so r issues its own
		// read rather than waiting on one that can no longer land.
		cmds = append(cmds, a.loadWorktreeCmd(), a.spinKick())
	case rowCommit:
		if a.needsFanout() {
			if f := a.startFanout(); f != nil {
				cmds = append(cmds, f)
			}
		} else if a.detail.dirtyOpts && a.selectedHash != "" && a.cursor < len(a.commits) {
			// A diff refetch left dirty by an option change mid-refresh
			// is re-issued in the pane's current mode.
			if a.detail.since.on {
				cmds = append(cmds, a.loadSinceCmd(a.commits[a.cursor]), a.spinKick())
			} else {
				cmds = append(cmds, a.loadDiffCmd(a.commits[a.cursor]), a.spinKick())
			}
		}
	}
	if p := a.armWorktreePoll(); p != nil {
		cmds = append(cmds, p)
	}
	return a, tea.Batch(cmds...)
}

// needsFanout reports whether the panes are missing data for the current
// selection. A commit's files and diff are immutable, so a refresh that
// re-derives the same selection does not re-fetch them; the worktree
// content is live and reloads when its options or snapshot do.
func (a App) needsFanout() bool {
	if a.repo == nil {
		return false
	}
	switch a.selKind {
	case rowCommit:
		return a.selectedHash != "" &&
			(a.filesHash != a.selectedHash || a.detail.hash != a.selectedHash)
	case rowWorktree:
		return !a.wtLoaded || a.wtOptsFP != a.optsFingerprint()
	default:
		return false
	}
}

// startFanout starts the content loads for the current selection: the
// commit's files and diff, or the worktree snapshot for the synthetic row.
// For commits the detail header renders immediately from the commit
// already in the list; only the diff body waits on git. Content belonging
// to a different selection is dropped, never shown half-overlapping the
// new header.
//
// It takes a pointer receiver on purpose: the state changes must survive
// in the caller's model, which is exactly what the returned command is
// attributed to.
func (a *App) startFanout() tea.Cmd {
	if !a.needsFanout() {
		return nil
	}
	switch a.selKind {
	case rowCommit:
		if a.cursor >= len(a.commits) {
			return nil
		}
		commit := a.commits[a.cursor]
		a.fileCursor = 0
		a.filesErr = ""
		a.detail.err = ""
		if a.detail.commit.Hash != commit.Hash {
			a.detail.dropContent()
		}
		a.detail.commit = commit
		a.projectCommitFiles()
		a.rebuildFilesLines()
		a.rebuildDetailLines()
		return tea.Batch(a.loadFilesCmd(commit), a.loadDiffCmd(commit), a.spinKick())
	case rowWorktree:
		// The panes were re-pointed by selectWorktree; the snapshot
		// read itself is the fan-out. A read of the current state
		// already in flight is that fan-out: a second one would race
		// it, and the older read landing last could pair stale content
		// with a fresh fingerprint. A read a refresh has staled does
		// not count, so its replacement still goes out.
		if a.wtInFlight() {
			return nil
		}
		return tea.Batch(a.loadWorktreeCmd(), a.spinKick())
	}
	return nil
}

// selectCommitAt moves the selection to the real commit at list index ci,
// tracked by full hash so list offsets (the synthetic row) never move it.
// Every actual change bumps the generation, killing loads for the previous
// selection, and re-points the panes at the commit: cached content (files
// list, diff) re-projects without a refetch, everything else shows its
// loading state until the fan-out lands. It reports whether the selection
// changed.
func (a *App) selectCommitAt(ci int) bool {
	if len(a.commits) == 0 {
		return false
	}
	ci = clamp(ci, 0, len(a.commits)-1)
	commit := a.commits[ci]
	changed := a.selKind != rowCommit || a.selectedHash != commit.Hash
	a.cursor = ci
	a.selKind = rowCommit
	a.selectedHash = commit.Hash
	a.selManual = true
	if changed {
		a.gen++
		a.pendingG = false
		a.resetSelectionScoped()
		a.projectCommitFiles()
		a.fileCursor = 0
		a.filesErr = ""
		a.detail.err = ""
		if a.detail.hash == commit.Hash && !a.detail.dirtyOpts {
			// The loaded diff is this commit's under the current viewer
			// options: restore its header (the worktree view had cleared
			// it) and read position without re-fetching.
			a.detail.commit = commit
			a.detail.wt = nil
			a.detail.row = 0
			a.detail.view.Top()
		} else {
			// Content missing or options moved: drop it; the dropped hash
			// marks the detail stale so the fan-out refetches it.
			a.detail.dropContent()
			a.detail.dirtyOpts = false
			a.detail.commit = commit
		}
		a.rebuildFilesLines()
		a.rebuildDetailLines()
	}
	a.rebuildCommitsLines()
	return changed
}

// selectWorktree moves the selection onto the synthetic uncommitted row.
// The panes switch to the worktree view (category-tagged files and
// diff sections); the commit cursor is left in place so navigation off
// the row lands on a sensible commit.
func (a *App) selectWorktree() bool {
	if !a.wtVisible() {
		return false
	}
	changed := a.selKind != rowWorktree
	a.selKind = rowWorktree
	a.selectedHash = ""
	a.selManual = true
	if changed {
		a.gen++
		a.pendingG = false
		a.resetSelectionScoped()
		// The commit's loaded content stays cached (hidden behind the
		// worktree view) so returning to it does not re-fetch; only the
		// header and the read position reset.
		a.detail.commit = git.Commit{}
		a.detail.row = 0
		a.detail.view.Top()
		a.detail.err = ""
		a.filesErr = ""
		a.projectWorktreeFiles()
		a.applyWorktreeDetail()
		a.fileCursor = 0
		a.rebuildFilesLines()
		a.rebuildDetailLines()
	}
	a.rebuildCommitsLines()
	return changed
}

// selectVirtual moves the selection to a virtual list row: row 0 is the
// synthetic worktree row while it is visible, and row i+wtOffset is commit
// i. Out-of-range rows clamp, so the top and bottom rows are stable
// targets for gg and G.
func (a *App) selectVirtual(v int) bool {
	max := a.wtOffset() + len(a.commits) - 1
	if max < 0 {
		max = 0
	}
	v = clamp(v, 0, max)
	if v == 0 && a.wtVisible() {
		return a.selectWorktree()
	}
	return a.selectCommitAt(v - a.wtOffset())
}

// virtualRow is the display row of the current selection.
func (a App) virtualRow() int {
	if a.selKind == rowWorktree {
		return 0
	}
	if a.selKind != rowCommit {
		return 0
	}
	return a.cursor + a.wtOffset()
}

// resetSelectionScoped drops viewer state tied to one commit: the merge
// first-parent toggle and the since-diff mode.
func (a *App) resetSelectionScoped() {
	a.firstParent = false
	a.detail.dropSince()
}

// fail raises the error overlay for a pane (spec §5: GitError surfaced
// in an error overlay). A later failure replaces it.
func (a *App) fail(pane string, err error) {
	a.errOverlay = err.Error()
	a.errFrom = pane
}

// succeed clears the overlay when the pane that raised it recovers.
func (a *App) succeed(pane string) {
	if a.errFrom == pane {
		a.errOverlay, a.errFrom = "", ""
	}
}

func (a App) commitsLoaded(msg commitsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.globalSeq {
		return a, nil // stale: a newer list is already on its way
	}
	a.commitsLoading = false
	if msg.err != nil {
		a.commitsErr = msg.err.Error()
		a.fail("commits", msg.err)
		a.rebuildCommitsLines()
		return a, nil
	}
	a.commitsErr = ""
	a.succeed("commits")
	a.commits = msg.commits
	a.commitIndex = make(map[string]int, len(a.commits))
	for i, c := range a.commits {
		a.commitIndex[c.Hash] = i
	}
	a.commitsLoadedOnce = true

	switch {
	case len(a.commits) == 0:
		// An unborn branch or an emptied window: a dirty worktree keeps
		// the three-pane view around the synthetic row, which carries
		// its own panes; a clean one has nothing selected.
		if a.selKind == rowCommit {
			a.selKind = rowNone
			a.selectedHash = ""
			a.resetSelectionScoped()
			a.files = nil
			a.filesHash = ""
			a.fileCursor = 0
			a.detail.reset()
		}
	case a.selKind == rowWorktree:
		// The synthetic row is selected and stays selected while it is
		// visible; the commit cursor keeps its position for navigation.
		if a.selectedHash != "" {
			if i, ok := a.commitIndex[a.selectedHash]; ok {
				a.cursor = i
			}
		}
	case a.selKind != rowCommit:
		// Nothing was selected (a fresh start or a prior fallback): the
		// first commit is the starting point; the worktree row claims
		// the selection in the reconcile below when it is visible.
		a.cursor = 0
		a.selKind = rowCommit
		a.selManual = false
		a.selectedHash = a.commits[0].Hash
		a.resetSelectionScoped()
	default:
		// Cursor stability: re-derive the index from the stored hash; if
		// the commit vanished, keep the nearest position.
		i, ok := a.commitIndex[a.selectedHash]
		if !ok {
			i = min(a.cursor, len(a.commits)-1)
			a.selectedHash = a.commits[i].Hash
			a.selManual = false
			a.resetSelectionScoped()
		}
		a.cursor = i
	}
	// Align the selection with the row's presence regardless of arrival
	// order: a vanished row falls back to the first commit, a newly
	// visible row takes the non-manual initial selection.
	a.reconcileWorktreeRow()
	a.rebuildCommitsLines()
	a.applyState()
	if a.selKind == rowNone {
		a.rebuildDetailLines()
		return a, nil
	}
	return a, a.startFanout()
}

func (a App) filesLoaded(msg filesLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.gen || msg.hash != a.selectedHash || a.selKind != rowCommit {
		return a, nil
	}
	a.filesErr = ""
	if msg.err != nil {
		a.filesErr = msg.err.Error()
		a.commitFiles = nil
		a.files = nil
		a.fail("files", msg.err)
	} else {
		a.commitFiles = commitFileRows(msg.files)
		a.files = a.commitFiles
		a.succeed("files")
	}
	a.filesHash = msg.hash
	a.fileCursor = 0
	a.rebuildFilesLines()
	return a, nil
}

func (a App) diffLoaded(msg diffLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.gen || msg.hash != a.selectedHash {
		return a, nil
	}
	if msg.err != nil {
		a.fail("diff", msg.err)
	} else {
		a.succeed("diff")
	}
	a.detail.apply(msg.hash, msg.diffs, msg.err)
	a.rebuildDetailLines()
	return a, nil
}

func (a App) sinceLoaded(msg sinceLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.gen || msg.hash != a.selectedHash {
		return a, nil // stale: the selection or the options moved on
	}
	if msg.err != nil {
		a.fail("since", msg.err)
	} else {
		a.succeed("since")
	}
	a.detail.applySince(msg.hash, msg.base, msg.count, msg.diffs, msg.err)
	a.rebuildDetailLines()
	return a, nil
}

func (a App) statusLoaded(msg statusLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != a.globalSeq {
		return a, nil
	}
	a.statusLoading = false
	if msg.err != nil {
		// A failed status read is not a clean tree and not an unborn
		// one: the startup prior keeps the coarse state until a read
		// succeeds.
		a.fail("status", msg.err)
		return a, nil
	}
	a.succeed("status")
	a.status = msg.status
	a.statusLoadedOnce = true
	// The live status can move the coarse state without any selection
	// change — an unborn HEAD that got its first commit while the app
	// was open, or a filtered window on a repository that does have
	// commits — so the state re-derives from it.
	a.applyState()
	return a, nil
}

// now returns the configured clock.
func (a App) now() time.Time { return a.nowFn() }

// scrollPercent is the focused pane's scroll percentage for the hints bar.
// The commits pane counts virtual rows: the synthetic worktree row (when
// visible) is row 0, above the commit list.
func (a App) scrollPercent() int {
	switch a.focus {
	case focusFiles:
		return percentPosition(a.fileCursor, len(a.files))
	case focusDetail:
		return int(a.detail.view.Percent() * 100)
	default:
		return percentPosition(a.virtualRow(), len(a.commits)+a.wtOffset())
	}
}

// statusInfo collects what status bar row 1 renders.
func (a App) statusInfo() ui.StatusInfo {
	info := ui.StatusInfo{
		Repo:     a.cfg.RepoName,
		Branch:   a.status.Branch,
		Detached: a.status.Detached,
		Ahead:    a.status.Ahead,
		Behind:   a.status.Behind,
		Dirty:    a.status.Dirty,
		Shallow:  a.status.Shallow,
		NCommits: len(a.commits),
		Loading:  a.anyLoading(),
		Spinner:  a.spinner.View(),
		ASCII:    a.cfg.ASCII,
	}
	if a.status.Detached && len(a.status.OID) >= abbrevLen {
		info.DetachedAbbr = a.status.OID[:abbrevLen]
	}
	return info
}

// View implements tea.Model.
func (a App) View() tea.View {
	v := tea.NewView(a.content())
	v.AltScreen = true
	if !a.cfg.NoMouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// content renders the current frame. It reads state only.
func (a App) content() string {
	switch a.state {
	case stateNoSize:
		// No usable size yet: render nothing.
		return ""
	case stateTooSmall:
		return a.tooSmallView()
	case stateEmptyRepo:
		return a.emptyView()
	case stateNoMatch:
		return a.noMatchView()
	}
	if a.help {
		return a.helpOverlay()
	}
	if a.errOverlay != "" {
		return a.errorOverlay()
	}
	main := a.panesView()
	hints := hintsFor(a.focus)
	if a.hint != "" {
		// A transient message (root-commit since-diff explanation)
		// replaces the key hints until the next input.
		hints = ui.StyleMod.Render(a.hint)
	}
	bar1 := ui.StatusBar(a.statusInfo(), a.width)
	bar2 := ui.HintsBar(hints, a.scrollPercent(), a.width)
	return lipgloss.JoinVertical(lipgloss.Left, main, bar1, bar2)
}

// errorOverlay renders a modal overlay for a failed load (spec §5):
// the pane's error, a dismiss hint, and a retry hint. Any key closes
// it; a successful load of the same pane clears it automatically.
func (a App) errorOverlay() string {
	body := ui.StyleDel.Render("git error: "+a.errOverlay) + "\n\n" +
		"any key dismisses · r retries the load"
	boxW := min(max(lipgloss.Width(body)+8, 40), a.width-4)
	box := ui.Pane{
		Title: "load failed",
		ASCII: a.cfg.ASCII,
	}.Render(body, boxW, 5)
	return lipgloss.Place(a.width, a.height, lipgloss.Center, lipgloss.Center, box)
}

// panesView composes the three-pane layout: commits on the left, files
// and detail stacked on the right (spec §7.1). Zoomed views render only
// the focused pane, full-screen (FR-16).
func (a App) panesView() string {
	filesTitle := fmt.Sprintf("files (Δ %d)", len(a.files))
	if a.cfg.ASCII {
		filesTitle = fmt.Sprintf("files (%d)", len(a.files))
	}
	if a.zoom {
		switch a.focus {
		case focusCommits:
			return a.paneBox(fmt.Sprintf("commits (%d)", len(a.commits)), a.commitsView.View(), a.width, a.lay.commitsH, true)
		case focusFiles:
			return a.paneBox(filesTitle, a.filesView.View(), a.width, a.lay.filesH, true)
		default:
			return a.paneBox("detail", a.detail.view.View(), a.width, a.lay.detailH, true)
		}
	}
	left := a.paneBox(fmt.Sprintf("commits (%d)", len(a.commits)), a.commitsView.View(), a.lay.leftW, a.lay.commitsH, a.focus == focusCommits)
	files := a.paneBox(filesTitle, a.filesView.View(), a.lay.rightW, a.lay.filesH, a.focus == focusFiles)
	detail := a.paneBox("detail", a.detail.view.View(), a.lay.rightW, a.lay.detailH, a.focus == focusDetail)
	right := lipgloss.JoinVertical(lipgloss.Left, files, detail)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

// paneBox renders one titled, bordered pane, skipping zero-size boxes.
func (a App) paneBox(title, body string, w, h int, focused bool) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	return ui.Pane{
		Title:   title,
		Focused: focused,
		ASCII:   a.cfg.ASCII,
	}.Render(body, w, h)
}

// tooSmallView renders the too-small error state.
func (a App) tooSmallView() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", ui.StyleBold.Render("Terminal too small"))
	fmt.Fprintf(&b, "squint needs at least %d columns by %d rows.\n", minWidth, minHeight)
	fmt.Fprintf(&b, "This terminal is %d by %d. Enlarge the window and try again.\n", a.width, a.height)
	fmt.Fprintf(&b, "\n%s", ui.StyleFaint.Render("Press q to quit."))
	return b.String()
}

// emptyView renders the empty-repository state.
func (a App) emptyView() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", ui.StyleBold.Render("squint · "+a.cfg.RepoName))
	fmt.Fprint(&b, "No commits yet.\n\n")
	fmt.Fprintf(&b, "%s", ui.StyleFaint.Render("Make the first commit and squint will show it here."))
	return b.String()
}

// noMatchView renders the state where the repository has commits but the
// active filters matched none of them and the worktree is clean.
func (a App) noMatchView() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", ui.StyleBold.Render("squint · "+a.cfg.RepoName))
	fmt.Fprint(&b, "No matching history.\n\n")
	fmt.Fprintf(&b, "%s", ui.StyleFaint.Render("The current filters matched no commits. Adjust or clear them to see history."))
	return b.String()
}
