package model

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/git/testfixture"
	"github.com/smhanov/squint/internal/ui"
	"github.com/smhanov/squint/internal/watch"
)

// worktree_test.go covers the synthetic "Uncommitted changes" row:
// presence and initial selection, category-tagged files and exact jump
// targets, transitions (dirty/clean, unborn, filtered), polling and
// refresh, options, and failure handling. Fixtures are dirtied through
// the sanctioned testfixture.Git entry point; polls are fed with real
// git.WorktreePoll results so the fingerprints are honest.

// writeTreeFile writes root/rel with parent directories, like the
// git-layer suite's helper.
func writeTreeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// dirtyBasic makes the fixture dirty on every category at once: a
// staged edit to src/app.go that the worktree then reverses (the same
// path in two categories), an unstaged-only edit to tools/run.sh, and a
// nested untracked file.
func dirtyBasic(t *testing.T, root string) {
	t.Helper()
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"staged edit\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"reversed in worktree\")\n}\n")
	writeTreeFile(t, root, "tools/run.sh", "#!/bin/sh\nexec ./app --debug\n")
	writeTreeFile(t, root, "scratch/notes.txt", "untracked note\n")
}

// dirtyHarness builds the named fixture, dirties it before the app
// starts, and returns a fully loaded harness: the first poll lands
// during Init, the row appears and takes the initial selection, and the
// snapshot has landed.
func dirtyHarness(t *testing.T, name testfixture.Name) *harness {
	t.Helper()
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, name)
	dirtyBasic(t, root)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatalf("discover fixture repo: %v", err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName:     "demo",
		HasCommits:   name != testfixture.Empty,
		Repo:         repo,
		Now:          func() time.Time { return pinnedNow },
		NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	h.exec(h.app.Init())
	return h
}

// feedPoll runs a real poll — scoped exactly like the app's armed poll,
// so a pathspec-constrained view gets a scoped result — and feeds its
// result through Update the way the armed tick would.
func (h *harness) feedPoll() {
	h.t.Helper()
	entries, fp, err := git.WorktreePoll(h.t.Context(), h.repo, h.app.cfg.Paths)
	if err != nil {
		h.t.Fatalf("WorktreePoll: %v", err)
	}
	h.send(worktreePollMsg{seq: h.app.globalSeq, entries: entries, fp: fp})
}

// wtFileRow finds a files-pane row by category marker and path.
func (h *harness) wtFileRow(marker, path string) (int, bool) {
	for i, r := range h.app.files {
		if r.key.wt && r.key.cat.Marker() == marker && r.entry.Path == path {
			return i, true
		}
	}
	return 0, false
}

// wtGroupSpan finds the detail span of the file in the named category
// group (marker + path).
func (h *harness) wtGroupSpan(marker, path string) (fileSpan, bool) {
	for _, s := range h.app.detail.spans {
		if s.key.wt && s.key.cat.Marker() == marker && s.key.path == path {
			return s, true
		}
	}
	return fileSpan{}, false
}

// ---- AC1: row presence, initial selection, no fabricated metadata ----

// A clean repository shows no synthetic row: the first row is a commit.
func TestWorktreeRowCleanRepo(t *testing.T) {
	h := newHarness(t, testfixture.Basic)
	h.feedPoll() // the armed check lands: the tree is clean

	if h.app.wtVisible() {
		t.Fatalf("clean worktree shows the row (%d entries)", len(h.app.wtEntries))
	}
	if h.app.selKind != rowCommit || h.app.selectedHash != h.app.commits[0].Hash {
		t.Errorf("clean repo: selection = %v %q, want the first commit", h.app.selKind, h.app.selectedHash)
	}
	if strings.Contains(h.frame(), "Uncommitted changes") {
		t.Error("clean repo frame shows the uncommitted row")
	}
	// The first rendered list row is a commit row.
	lines := strings.Split(h.app.commitsView.View(), "\n")
	if len(lines) == 0 || !strings.Contains(lines[0], h.app.commits[0].Abbrev) {
		t.Errorf("first list row %q, want the newest commit", lines[0])
	}
}

// A repository that starts dirty shows exactly one first row, selects
// it, and shows no fabricated commit metadata for it.
func TestWorktreeRowDirtyInitialSelection(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)

	if !h.app.wtVisible() {
		t.Fatal("dirty worktree did not show the row after the first poll")
	}
	if h.app.selKind != rowWorktree {
		t.Fatalf("dirty start: selection = %v, want the synthetic row", h.app.selKind)
	}
	if h.app.selectedHash != "" {
		t.Errorf("row selection carries a hash %q; it must have none", h.app.selectedHash)
	}

	frame := h.frame()
	for _, want := range []string{"Uncommitted changes", "working tree · current state"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame missing %q:\n%s", want, frame)
		}
	}
	// No fabricated commit metadata in the detail: no author line and
	// no since banner (checked on the detail pane, since the commits
	// pane's key hints legitimately mention "since").
	all := h.detailText()
	if strings.Contains(all, "fixture@squint.test") || strings.Contains(all, "since ") {
		t.Errorf("detail fabricated commit metadata:\n%s", all)
	}
	for _, want := range []string{"Staged (", "Unstaged (", "Untracked ("} {
		if !strings.Contains(all, want) {
			t.Errorf("detail missing the %q group header:\n%s", want, all)
		}
	}

	// The files pane is category-tagged and sorted.
	markers := map[string]bool{}
	for _, r := range h.app.files {
		if !r.key.wt {
			t.Fatalf("files pane row %q is not worktree-tagged", r.entry.Path)
		}
		markers[r.key.cat.Marker()+r.entry.Path] = true
	}
	for _, want := range []string{
		"S" + "src/app.go", "W" + "src/app.go", "W" + "tools/run.sh", "?" + "scratch/notes.txt",
	} {
		if !markers[want] {
			t.Errorf("files pane missing row %q (have %v)", want, markers)
		}
	}
	if len(h.app.files) != 4 {
		t.Errorf("files pane has %d rows, want the 4 category entries", len(h.app.files))
	}
	// The same path in two categories is two rows, in category order.
	if i, ok := h.wtFileRow("S", "src/app.go"); !ok || i != 0 {
		t.Errorf("staged src/app.go row at %d, want first (category order)", i)
	}
	if i, ok := h.wtFileRow("W", "src/app.go"); !ok || i != 1 {
		t.Errorf("unstaged src/app.go row at %d, want second", i)
	}
}

// -n 1 bounds the commit list only: the row adds one more selectable
// entry without counting as a commit.
func TestWorktreeRowWithN1(t *testing.T) {
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Basic)
	dirtyBasic(t, root)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo, N: 1,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	h.exec(h.app.Init())

	if len(h.app.commits) != 1 {
		t.Fatalf("-n 1: commits = %d, want 1", len(h.app.commits))
	}
	if !h.app.wtVisible() {
		t.Fatal("row missing with -n 1")
	}
	// The list has two selectable rows: the row and one commit.
	if got := len(h.app.commits) + h.app.wtOffset(); got != 2 {
		t.Errorf("selectable rows = %d, want 2 (row + one commit)", got)
	}
	if !strings.Contains(h.frame(), "1 commit") {
		t.Error("status bar count includes the synthetic row")
	}
}

// ---- AC1/AC4: arrival orders and non-stealing of manual selections ----

// Poll before list: the row appears first and takes the selection; the
// later commit list keeps it.
func TestWorktreeRowPollBeforeList(t *testing.T) {
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Basic)
	dirtyBasic(t, root)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})

	// Feed the poll before the commit list lands.
	entries, fp, err := git.WorktreePoll(h.t.Context(), repo, nil)
	if err != nil || len(entries) == 0 {
		t.Fatalf("fixture poll: %v (%d entries)", err, len(entries))
	}
	h.send(worktreePollMsg{seq: h.app.globalSeq, entries: entries, fp: fp})
	if h.app.selKind != rowWorktree {
		t.Fatalf("poll first: selection = %v, want the row", h.app.selKind)
	}

	// Now the commit list lands: the row keeps the selection.
	commits, err := git.ListCommits(h.t.Context(), repo, git.LogOpts{})
	if err != nil || len(commits) == 0 {
		t.Fatalf("list: %v", err)
	}
	h.send(commitsLoadedMsg{commits: commits, gen: h.app.globalSeq})
	if h.app.selKind != rowWorktree {
		t.Fatalf("after the list landed, selection = %v, want the row kept", h.app.selKind)
	}
	if len(h.app.commits) == 0 {
		t.Error("commit list lost")
	}
}

// A dirty worktree must not steal a commit the user already selected.
func TestWorktreeRowDoesNotStealManualSelection(t *testing.T) {
	h := newHarness(t, testfixture.Basic)
	// Select the second commit manually.
	h.press("j")
	want := h.app.selectedHash
	if !h.app.selManual {
		t.Fatal("j did not mark the selection manual")
	}

	dirtyBasic(t, h.repo.Root)
	h.feedPoll()

	if !h.app.wtVisible() {
		t.Fatal("row did not appear")
	}
	if h.app.selKind != rowCommit || h.app.selectedHash != want {
		t.Errorf("manual selection stolen: %v %q, want commit %q", h.app.selKind, h.app.selectedHash, want)
	}
	// The row renders above the commit list while the commit stays
	// selected: the files pane still shows the commit's files.
	lines := strings.Split(h.app.commitsView.View(), "\n")
	if len(lines) == 0 || !strings.Contains(lines[0], "Uncommitted changes") {
		t.Errorf("row missing from the top of the list:\n%s", lines)
	}
	for _, r := range h.app.files {
		if r.key.wt {
			t.Error("files pane shows worktree rows for a manual commit selection")
		}
	}
}

// ---- AC2: staged edit reversed in the worktree ----

// The same path in two categories yields two rows and two sections;
// file Enter and [ / ] each reach the matching occurrence, and the
// sections carry their own content.
func TestWorktreeRowReversedStagedEdit(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected in the dirty fixture")
	}

	// Both occurrences are selectable rows.
	si, ok := h.wtFileRow("S", "src/app.go")
	if !ok {
		t.Fatal("no staged src/app.go row")
	}
	wi, ok := h.wtFileRow("W", "src/app.go")
	if !ok {
		t.Fatal("no unstaged src/app.go row")
	}
	if si == wi {
		t.Fatal("the two occurrences share a row index")
	}

	// Both sections exist and are distinct spans.
	sSpan, ok := h.wtGroupSpan("S", "src/app.go")
	if !ok {
		t.Fatal("no staged section span")
	}
	wSpan, ok := h.wtGroupSpan("W", "src/app.go")
	if !ok {
		t.Fatal("no unstaged section span")
	}
	if sSpan.start == wSpan.start {
		t.Fatal("the two sections share a span")
	}

	// Both sections carry their own content.
	all := h.detailText()
	if i := strings.Index(all, "staged edit"); i < 0 {
		t.Errorf("detail missing the staged content:\n%s", all)
	}
	if i := strings.Index(all, "reversed in worktree"); i < 0 {
		t.Errorf("detail missing the reversed worktree content:\n%s", all)
	}

	// Enter on each row jumps to its own section. Enter moves focus to
	// the detail pane, so the files pane is re-focused before each jump.
	h.press("2") // focus files
	h.moveFileTo(si)
	h.press("enter")
	if h.app.detail.row != sSpan.start {
		t.Errorf("enter on the staged row: detail row %d, want span start %d", h.app.detail.row, sSpan.start)
	}
	if h.app.fileCursor != si {
		t.Errorf("fileCursor = %d, want %d", h.app.fileCursor, si)
	}
	h.press("2")
	h.moveFileTo(wi)
	h.press("enter")
	if h.app.detail.row != wSpan.start {
		t.Errorf("enter on the unstaged row: detail row %d, want span start %d", h.app.detail.row, wSpan.start)
	}

	// [ / ] in the detail pane walks the two sections and moves the
	// files cursor to the matching occurrence each time.
	h.press("3")
	h.press("[") // previous section: the unstaged one (we are at it) → staged
	if h.app.detail.row != sSpan.start {
		t.Errorf("[ from the unstaged section: row %d, want the staged span %d", h.app.detail.row, sSpan.start)
	}
	if got, _ := h.wtFileRow("S", "src/app.go"); h.app.fileCursor != got {
		t.Errorf("[ moved the files cursor to %d, want the staged row %d", h.app.fileCursor, got)
	}
	h.press("]") // back to the unstaged section
	if h.app.detail.row != wSpan.start {
		t.Errorf("] from the staged section: row %d, want the unstaged span %d", h.app.detail.row, wSpan.start)
	}
}

// moveFileTo parks the files-pane cursor on the given row.
func (h *harness) moveFileTo(i int) {
	h.t.Helper()
	h.app.fileCursor = i
	h.app.rebuildFilesLines()
}

// detailAllLines returns the detail pane's full content lines. The
// scroller exposes only a visible window, so the helper captures the top
// and bottom windows and stitches them into the whole content, restoring
// the original scroll offset afterwards.
func detailAllLines(view *ui.Scroller) []string {
	total := view.ContentRows()
	if total == 0 {
		return nil
	}
	save := view.Offset()
	defer view.SetOffset(save)
	h := view.Height()
	view.Top()
	lines := strings.Split(view.View(), "\n")
	if total <= h {
		if len(lines) > total {
			lines = lines[:total]
		}
		return lines
	}
	view.Bottom()
	bot := strings.Split(view.View(), "\n")
	if total < 2*h {
		// The two windows overlap; drop the duplicated head of the
		// bottom window.
		bot = bot[2*h-total:]
	}
	out := make([]string, 0, total)
	out = append(out, lines...)
	out = append(out, bot...)
	return out[:total]
}

// detailAllLines returns the harness app's detail pane content lines.
func (h *harness) detailAllLines() []string {
	return detailAllLines(&h.app.detail.view)
}

// detailText is the detail pane content as plain text: ANSI stripped
// (syntax highlighting splits lines with escape codes, so substring
// checks run against the stripped form) and newline-joined.
func (h *harness) detailText() string {
	lines := h.detailAllLines()
	for i, l := range lines {
		lines[i] = stripANSI(l)
	}
	return strings.Join(lines, "\n")
}

// ---- AC3: entry variety in the model view ----

// Untracked variety: nested, empty, binary, symlink, odd names, ignored
// absent — each renders a row and a section with the right content or
// placeholder.
func TestWorktreeRowUntrackedVariety(t *testing.T) {
	h := newHarness(t, testfixture.Basic)
	root := h.repo.Root
	writeTreeFile(t, root, "scratch/deep/nested.txt", "nested untracked\n")
	writeTreeFile(t, root, "empty.txt", "")
	writeTreeFile(t, root, "blob.bin", string([]byte{0x00, 0x01, 0x02, 0xFF}))
	if err := os.Symlink("blob.bin", filepath.Join(root, "link.bin")); err != nil {
		t.Fatal(err)
	}
	writeTreeFile(t, root, "weird file.txt", "space name\n")
	writeTreeFile(t, root, "tab\tname.txt", "tab name\n")
	writeTreeFile(t, root, "-dash.txt", "leading dash\n")
	writeTreeFile(t, root, "日本語.txt", "unicode name\n")
	writeTreeFile(t, root, ".gitignore", "ignored.txt\n")
	writeTreeFile(t, root, "ignored.txt", "should not appear\n")
	testfixture.Git(t, root, "add", ".gitignore") // the ignore rule itself is staged; the ignored file is not dirty

	h.feedPoll()
	if !h.app.wtVisible() {
		t.Fatal("untracked variety did not show the row")
	}
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected")
	}

	all := h.detailText()
	for _, want := range []string{
		"scratch/deep/nested.txt", "nested untracked",
		"empty.txt", "(empty file)",
		"blob.bin", "[binary",
		"link.bin", "link → blob.bin",
		"weird file.txt", "space name",
		"日本語.txt", "unicode name",
		"-dash.txt", "leading dash",
		".gitignore", "ignored.txt", // the staged rule and its added line
	} {
		if !strings.Contains(all, want) {
			t.Errorf("detail missing %q", want)
		}
	}
	// The ignored file renders nowhere: no untracked row, and its
	// content (unique to it — the staged rule only adds the pattern)
	// does not appear in the detail.
	if _, ok := h.wtFileRow("?", "ignored.txt"); ok {
		t.Error("ignored file listed as untracked")
	}
	if strings.Contains(all, "should not appear") {
		t.Error("ignored file content rendered")
	}
	// The tab-name path survives as one row.
	if _, ok := h.wtFileRow("?", "tab\tname.txt"); !ok {
		t.Error("tab-name row missing from the files pane")
	}
}

// Staged rename, staged delete, and intent-to-add each render the right
// letter and content.
func TestWorktreeRowStagedRenameDeleteIntent(t *testing.T) {
	h := newHarness(t, testfixture.Basic)
	root := h.repo.Root
	// Staged rename.
	testfixture.Git(t, root, "mv", "README.md", "README.new.md")
	// Staged delete.
	testfixture.Git(t, root, "rm", "-q", "tools/run.sh")
	// Intent-to-add: the index knows the path, the worktree has it.
	writeTreeFile(t, root, "planned.txt", "planned content\n")
	testfixture.Git(t, root, "add", "--intent-to-add", "planned.txt")

	h.feedPoll()
	if !h.app.wtVisible() {
		t.Fatal("row missing")
	}
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected")
	}

	// Rename: R row with the old → new display.
	ri, ok := h.wtFileRow("S", "README.new.md")
	if !ok {
		t.Fatal("staged rename row missing")
	}
	row := fileRow(h.app.files[ri], false, 80, false)
	if !strings.Contains(row, "README.md → README.new.md") {
		t.Errorf("rename row %q missing old → new", stripANSI(row))
	}
	// Delete: D row.
	if _, ok := h.wtFileRow("S", "tools/run.sh"); !ok {
		t.Fatal("staged delete row missing")
	}
	// Intent-to-add: Git reports it as a worktree-side addition (the
	// index entry is empty), so it lands in the unstaged category with
	// an A letter, not under staged.
	ai, ok := h.wtFileRow("W", "planned.txt")
	if !ok {
		t.Fatal("intent-to-add row missing")
	}
	if got := h.app.files[ai].entry.Status; got != 'A' {
		t.Errorf("intent-to-add letter = %c, want A", got)
	}
	all := h.detailText()
	if !strings.Contains(all, "planned content") {
		t.Error("intent-to-add section missing the added content")
	}
	// The delete section: a deletion, no phantom content.
	if !strings.Contains(all, "exec ./app") {
		t.Errorf("staged delete section missing the removed line:\n%s", all)
	}
}

// A conflict lists the path as U under Unmerged with Git's worktree
// conflict diff (or the placeholder), never silently omitted.
func TestWorktreeRowConflict(t *testing.T) {
	h := newHarness(t, testfixture.Basic)
	root := h.repo.Root
	// Re-create the fixture suite's README.md conflict.
	testfixture.Git(t, root, "checkout", "-q", "-b", "conflict-branch")
	writeTreeFile(t, root, "README.md", "branch side of the conflict\n")
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "branch edit")
	testfixture.Git(t, root, "checkout", "-q", "main")
	writeTreeFile(t, root, "README.md", "main side of the conflict\n")
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "main edit")
	// A conflicted merge exits non-zero; that failure is the point.
	out := testfixture.GitAllowFail(t, root, "merge", "--no-commit", "--no-ff", "conflict-branch")
	if !strings.Contains(out, "CONFLICT") {
		t.Fatalf("expected a conflicted merge, got: %s", out)
	}

	h.feedPoll()
	if !h.app.wtVisible() {
		t.Fatal("conflict did not show the row")
	}
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected")
	}
	ui, ok := h.wtFileRow("U", "README.md")
	if !ok {
		t.Fatal("no U row for the conflicted path")
	}
	if got := h.app.files[ui].entry.Status; got != 'U' {
		t.Errorf("unmerged letter = %c, want U", got)
	}
	all := h.detailText()
	if !strings.Contains(all, "Unmerged (") {
		t.Errorf("no Unmerged group header:\n%s", all)
	}
	if !strings.Contains(all, "README.md") {
		t.Error("conflicted path missing from the detail")
	}
	if !strings.Contains(all, "branch side of the conflict") &&
		!strings.Contains(all, "main side of the conflict") &&
		!strings.Contains(all, "Unmerged —") {
		t.Error("conflict section has neither the worktree conflict diff nor the placeholder")
	}
}

// ---- AC4: transitions ----

// Dirty → clean: the row disappears and the selection falls back to the
// first commit.
func TestWorktreeRowCleanTransition(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected at start")
	}
	root := h.repo.Root
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "sweep the worktree")
	h.feedPoll() // clean now

	if h.app.wtVisible() {
		t.Fatal("clean transition kept the row")
	}
	if h.app.selKind != rowCommit || h.app.selectedHash != h.app.commits[0].Hash {
		t.Errorf("fallback selection = %v %q, want the first commit %q",
			h.app.selKind, h.app.selectedHash, h.app.commits[0].Hash)
	}
	if !strings.Contains(h.frame(), h.app.commits[0].Abbrev) {
		t.Error("first commit not rendered after the fallback")
	}
}

// Dirty → cleaner-but-still-dirty: the row stays and the selection is
// preserved; nothing churns.
func TestWorktreeRowStaysWhileStillDirty(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	genBefore := h.app.gen
	// Commit only part of the tree: the rest stays dirty.
	testfixture.Git(t, h.repo.Root, "commit", "-q", "--only", "src/app.go", "-m", "partial")
	h.feedPoll()

	if !h.app.wtVisible() {
		t.Fatal("still-dirty tree lost the row")
	}
	if h.app.selKind != rowWorktree {
		t.Errorf("selection = %v, want the row kept", h.app.selKind)
	}
	if h.app.gen == genBefore {
		t.Error("a changed fingerprint did not schedule a guarded refresh")
	}
}

// Unborn and dirty: the row carries the three-pane view; the first
// commit while open transitions without a restart.
func TestWorktreeRowUnbornDirtyAndFirstCommit(t *testing.T) {
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Empty)
	writeTreeFile(t, root, "first.txt", "born\n")
	testfixture.Git(t, root, "add", "first.txt")
	writeTreeFile(t, root, "stray.txt", "still untracked\n")
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName: "demo", HasCommits: false, Repo: repo,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	// Before any live read lands, the startup prior (no commits) puts
	// the app in the empty-repository state.
	if h.app.state != stateEmptyRepo {
		t.Fatalf("clean unborn start: state = %v, want stateEmptyRepo", h.app.state)
	}
	// The startup loads land, and with them the first worktree check:
	// the dirty tree turns the empty screen into the three-pane view
	// around the row.
	h.exec(h.app.Init())
	if h.app.state != stateOK {
		t.Fatalf("dirty unborn: state = %v, want stateOK", h.app.state)
	}
	if h.app.selKind != rowWorktree {
		t.Fatalf("dirty unborn: selection = %v, want the row", h.app.selKind)
	}
	if strings.Contains(h.frame(), "No commits yet") {
		t.Error("dirty unborn repo still shows the empty screen")
	}
	// The staged addition diffs against the empty tree.
	if !strings.Contains(h.detailText(), "born") {
		t.Error("unborn staged addition missing from the detail")
	}

	// The first commit lands while the app is open: the list appears,
	// the row stays (the untracked file keeps the tree dirty), and the
	// view stays the three-pane one.
	testfixture.Git(t, root, "commit", "-q", "-m", "first commit")
	h.press("r")
	if len(h.app.commits) != 1 {
		t.Fatalf("commits after the first commit = %d, want 1", len(h.app.commits))
	}
	if h.app.state != stateOK || !h.app.wtVisible() {
		t.Fatalf("after the first commit: state %v, row visible %v", h.app.state, h.app.wtVisible())
	}
	// Then the tree is swept fully clean: the row falls back to the
	// now-existing first commit.
	testfixture.Git(t, root, "add", "stray.txt")
	testfixture.Git(t, root, "commit", "-q", "-m", "second commit")
	h.press("r")
	if h.app.wtVisible() {
		t.Fatal("clean tree kept the row")
	}
	if h.app.selKind != rowCommit || h.app.selectedHash != h.app.commits[0].Hash {
		t.Errorf("fallback = %v %q, want the first commit", h.app.selKind, h.app.selectedHash)
	}
}

// A pathspec with no matching history and a clean scoped tree shows the
// no-matching-history state, not the empty-repo one; a matching change
// brings the row back into the three-pane view.
func TestWorktreeRowFilteredEmpty(t *testing.T) {
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Basic)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo, Paths: []string{"nonexistent/**"},
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	h.exec(h.app.Init())

	// A filter that matched nothing on a clean scoped tree: the
	// no-matching-history state, distinct from the empty-repo one.
	if h.app.state != stateNoMatch {
		t.Fatalf("filtered-empty: state = %v, want stateNoMatch", h.app.state)
	}
	if !strings.Contains(h.frame(), "No matching history") {
		t.Errorf("frame missing the no-match message:\n%s", h.frame())
	}
	// A change outside the pathspec: the repository-wide dirty flag is
	// set (the status read is not pathspec-scoped), while the scoped
	// status stays clean and the row stays hidden.
	writeTreeFile(t, root, "stray.txt", "outside the pathspec\n")
	h.press("r") // refresh is a global key: it re-reads the status
	if !h.app.status.Dirty {
		t.Error("repository-wide dirty flag not set while the pathspec hides the row")
	}
	if h.app.wtVisible() {
		t.Fatal("pathspec with no matching change showed the row")
	}
	if h.app.state != stateNoMatch {
		t.Fatalf("still filtered-empty: state = %v, want stateNoMatch", h.app.state)
	}
	// Now a change inside the pathspec: the row appears, the state
	// becomes the three-pane view, and the dirty flag renders in the
	// status bar.
	writeTreeFile(t, root, "nonexistent/new.txt", "matching change\n")
	h.feedPoll()
	if !h.app.wtVisible() {
		t.Fatal("matching change did not show the row")
	}
	if h.app.state != stateOK {
		t.Fatalf("matching change: state = %v, want stateOK", h.app.state)
	}
	if !strings.Contains(h.frame(), "dirty") {
		t.Error("status bar dirty flag missing with the row shown")
	}
}

// Pathspecs constrain every category through Git; changes outside the
// pathspec stay out of the row, and the scoped row is built only from
// matching entries.
func TestWorktreeRowPathspecConstrainsAllCategories(t *testing.T) {
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Basic)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo, Paths: []string{"src"},
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	h.exec(h.app.Init())

	// Dirty inside and outside the pathspec.
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"scoped\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	writeTreeFile(t, root, "README.md", "# outside\n")
	writeTreeFile(t, root, "stray.txt", "untracked outside\n")

	h.feedPoll()
	if !h.app.wtVisible() {
		t.Fatal("scoped change did not show the row")
	}
	for _, r := range h.app.files {
		if !strings.HasPrefix(r.entry.Path, "src/") {
			t.Errorf("files pane carries out-of-pathspec entry %q", r.entry.Path)
		}
	}
	if _, ok := h.wtFileRow("S", "src/app.go"); !ok {
		t.Error("scoped staged entry missing")
	}
	if _, ok := h.wtFileRow("W", "README.md"); ok {
		t.Error("out-of-pathspec unstaged entry leaked into the row")
	}
	if _, ok := h.wtFileRow("?", "stray.txt"); ok {
		t.Error("out-of-pathspec untracked file leaked into the row")
	}
}

// ---- AC5: polling detects worktree changes ----

// An unchanged poll resets nothing: no generation bump, no reload, no
// selection or display churn.
func TestWorktreeRowUnchangedPollNoChurn(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	gen := h.app.gen
	sel := h.app.selKind
	files := h.app.files
	h.feedPoll() // same fingerprint as the last adopted one

	if h.app.gen != gen {
		t.Error("unchanged poll bumped the generation")
	}
	if h.app.selKind != sel {
		t.Errorf("unchanged poll moved the selection to %v", h.app.selKind)
	}
	if len(h.app.files) != len(files) {
		t.Errorf("unchanged poll changed the files pane (%d → %d)", len(files), len(h.app.files))
	}
	if h.app.wtLoading {
		t.Error("unchanged poll started a load")
	}
}

// Editing an already-dirty file in place — same size, mtime restored —
// changes the fingerprint, and the next poll's guarded refresh shows
// the new content.
func TestWorktreeRowInPlaceEditDetected(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	full := filepath.Join(h.repo.Root, "src", "app.go")
	before, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	// Same length, different content.
	after := make([]byte, len(before))
	copy(after, before)
	for i, c := range []byte("REVERSED-BY-EDIT!!!") {
		if i < len(after) {
			after[i] = c
		}
	}
	// Keep the same size: pad the tail.
	if len(after) < len(before) {
		after = append(after, make([]byte, len(before)-len(after))...)
	}
	if err := os.WriteFile(full, after, 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(full); err == nil {
		_ = os.Chtimes(full, st.ModTime(), st.ModTime()) // restore mtime
	}

	genBefore := h.app.gen
	h.feedPoll() // the fingerprint moved: the guarded refresh runs

	if h.app.gen == genBefore {
		t.Fatal("in-place edit did not schedule a guarded refresh")
	}
	if h.app.selKind != rowWorktree {
		t.Fatalf("refresh moved the selection to %v", h.app.selKind)
	}
	all := h.detailText()
	if !strings.Contains(all, "REVERSED-BY-EDIT") {
		t.Error("new content not shown after the detected in-place edit")
	}
}

// Staging, creating, and deleting are each detected by the poll.
func TestWorktreeRowStageCreateDeleteDetected(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	root := h.repo.Root
	writeTreeFile(t, root, "tobedeleted.txt", "gone soon\n")
	h.feedPoll()
	if _, ok := h.wtFileRow("?", "tobedeleted.txt"); !ok {
		t.Fatal("created untracked file not detected")
	}
	// Delete it: the entry vanishes.
	if err := os.Remove(filepath.Join(root, "tobedeleted.txt")); err != nil {
		t.Fatal(err)
	}
	h.feedPoll()
	if _, ok := h.wtFileRow("?", "tobedeleted.txt"); ok {
		t.Error("deleted untracked file still listed")
	}
	// Stage the unstaged edit: it moves categories.
	testfixture.Git(t, root, "add", "tools/run.sh")
	h.feedPoll()
	if _, ok := h.wtFileRow("S", "tools/run.sh"); !ok {
		t.Error("staged entry not detected after git add")
	}
}

// r re-reads the selected worktree view immediately, without waiting
// for a poll interval.
func TestWorktreeRowRefreshReReadsImmediately(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	writeTreeFile(t, h.repo.Root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"refreshed\")\n}\n")
	h.press("r")
	if h.app.selKind != rowWorktree {
		t.Fatalf("refresh moved the selection to %v", h.app.selKind)
	}
	all := h.detailText()
	if !strings.Contains(all, "refreshed") {
		t.Error("r did not re-read the worktree content")
	}
}

// With the watcher on, a worktree edit is picked up by the poll
// (fsnotify watches .git metadata, not the worktree) within a bounded
// time, and an external commit still refreshes through the watcher.
func TestWorktreeRowLiveWatcherAndPoll(t *testing.T) {
	setPollInterval(t, 50*time.Millisecond)
	oldDebounce, oldPoll := watch.DebounceInterval, watch.PollInterval
	watch.DebounceInterval, watch.PollInterval = 20*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { watch.DebounceInterval, watch.PollInterval = oldDebounce, oldPoll })

	root := testfixture.New(t, testfixture.Basic)
	dirtyBasic(t, root)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	app := New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo, Watch: true,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	app = update(t, app, tea.WindowSizeMsg{Width: 120, Height: 40})
	defer app.watcher.Close()

	msgs := make(chan tea.Msg, 64)
	run := func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() { msgs <- cmd() }()
	}
	handle := func(msg tea.Msg) {
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				run(c)
			}
			return
		}
		next, cmd := app.Update(msg)
		app = next.(App)
		run(cmd)
	}
	run(app.Init())
	// Drain the startup loads.
	deadline := time.Now().Add(10 * time.Second)
	for len(app.commits) == 0 && time.Now().Before(deadline) {
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if len(app.commits) == 0 {
		t.Fatal("startup loads did not land")
	}
	for drain := 0; drain < 3; drain++ {
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(50 * time.Millisecond):
		}
	}

	// Edit the already-dirty worktree file; the poll must notice.
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"live edit\")\n}\n")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(appDetailText(app), "live edit") {
			break
		}
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(25 * time.Millisecond):
		}
	}
	if !strings.Contains(appDetailText(app), "live edit") {
		t.Error("worktree edit not shown within the poll bound")
	}

	// An external commit refreshes the list through the watcher path.
	before := len(app.commits)
	testfixture.Git(t, root, "commit", "--allow-empty", "-q", "-m", "external while dirty")
	deadline = time.Now().Add(3 * time.Second)
	for len(app.commits) != before+1 && time.Now().Before(deadline) {
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(25 * time.Millisecond):
		}
	}
	if len(app.commits) != before+1 {
		t.Errorf("list after the external commit = %d, want %d", len(app.commits), before+1)
	}
}

// detailAllLinesPublic is the test-side mirror of the harness helper
// for directly-updated apps (the live-watcher test drives app, not a
// harness).
func (a App) detailAllLinesPublic() []string { return detailAllLines(&a.detail.view) }

// appDetailText is the detail pane of a directly-driven app as plain
// (ANSI-stripped) text.
func appDetailText(a App) string {
	lines := a.detailAllLinesPublic()
	for i, l := range lines {
		lines[i] = stripANSI(l)
	}
	return strings.Join(lines, "\n")
}

// ---- AC7: viewer options and disabled keys on the row ----

// i/W/+/- refetch the snapshot under the new options; s/w are
// render-only; the refetched content actually changes shape.
func TestWorktreeRowOptionsRefetch(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	h.press("3") // focus detail

	gen := h.app.gen
	// i: intraline word-diff — a refetch with word segments.
	cmd := h.sendNoExec(key("i"))
	if !h.app.detail.wordDiff || !h.app.detail.dirtyOpts || !h.app.wtLoading {
		t.Fatalf("i on the row: wordDiff=%v dirtyOpts=%v wtLoading=%v",
			h.app.detail.wordDiff, h.app.detail.dirtyOpts, h.app.wtLoading)
	}
	if h.app.gen == gen {
		t.Error("i did not bump the generation")
	}
	h.exec(cmd)
	if h.app.detail.dirtyOpts || h.app.wtLoading {
		t.Error("word-diff snapshot did not land")
	}
	if !h.wtHasWords() {
		t.Error("refetched worktree diff carries no word segments")
	}

	// W: ignore-whitespace refetch.
	gen = h.app.gen
	h.press("W")
	if !h.app.detail.ignoreWS || h.app.gen == gen {
		t.Error("W on the row did not refetch")
	}
	// +: context refetch.
	gen = h.app.gen
	h.press("+")
	if h.app.detail.context != 4 || h.app.gen == gen {
		t.Error("+ on the row did not refetch with the new context")
	}

	// s and w are render-only: no generation bump, no load.
	gen = h.app.gen
	h.press("s")
	if h.app.gen != gen || h.app.wtLoading {
		t.Error("s on the row triggered a refetch")
	}
	if !h.app.detail.sideBySide {
		t.Error("s did not switch the row view to side-by-side")
	}
	h.press("w")
	if h.app.gen != gen || h.app.wtLoading {
		t.Error("w on the row triggered a refetch")
	}
}

// wtHasWords reports whether any worktree section line carries word
// segments.
func (h *harness) wtHasWords() bool {
	for _, sec := range h.app.detail.wt {
		for _, f := range sec.files {
			for _, hk := range f.fd.Hunks {
				for _, l := range hk.Lines {
					if l.HasWords() {
						return true
					}
				}
			}
		}
	}
	return false
}

// d, p, y, Y on the synthetic row explain themselves in the status bar
// and do no git work or clipboard writes.
func TestWorktreeRowKeyHints(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	gen := h.app.gen

	cmd := h.sendNoExec(key("d"))
	if h.app.detail.since.on || cmd != nil {
		t.Errorf("d on the row: since.on=%v cmd=%v, want a hint and no load", h.app.detail.since.on, cmd != nil)
	}
	if !strings.Contains(h.app.hint, "since-diff") {
		t.Errorf("d hint = %q", h.app.hint)
	}

	cmd = h.sendNoExec(key("p"))
	if h.app.firstParent || cmd != nil {
		t.Errorf("p on the row: firstParent=%v cmd=%v, want a hint and no load", h.app.firstParent, cmd != nil)
	}
	if !strings.Contains(h.app.hint, "first-parent") {
		t.Errorf("p hint = %q", h.app.hint)
	}

	cmd = h.sendNoExec(key("y"))
	if cmd != nil {
		t.Errorf("y on the row produced a clipboard command: %v", cmd)
	}
	if !strings.Contains(h.app.hint, "no hash") {
		t.Errorf("y hint = %q", h.app.hint)
	}
	cmd = h.sendNoExec(key("Y"))
	if cmd != nil {
		t.Error("Y on the row produced a clipboard command")
	}
	if h.app.gen != gen {
		t.Error("the row's disabled keys moved the generation")
	}
	// The hints render in the status bar.
	if !strings.Contains(h.frame(), "no hash") {
		t.Error("hint not rendered in the frame")
	}
}

// ---- AC8: failures, placeholders, out-of-order results ----

// A failed snapshot raises the overlay, keeps the last content, and r
// retries; stale snapshots (old generation, selection, or options) are
// dropped without touching the pane.
func TestWorktreeRowSnapshotErrorAndStaleDrops(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	if h.app.selKind != rowWorktree {
		t.Fatal("row not selected")
	}
	baseGen := h.app.gen
	baseOpts := h.app.optsFingerprint()
	before := h.detailText()

	// A failed read: overlay up, last content kept.
	h.send(worktreeSnapshotMsg{gen: baseGen, sel: rowWorktree, opts: baseOpts, err: errFake("boom")})
	if !strings.Contains(h.frame(), "git error: boom") {
		t.Error("snapshot error did not raise the overlay")
	}
	if got := h.detailText(); got != before {
		t.Errorf("a failed read changed the rendered content:\n%s", got)
	}
	// Dismiss and retry with r: the guarded re-read lands and the
	// overlay clears.
	h.press("j") // any key dismisses
	h.press("r")
	if strings.Contains(h.frame(), "git error: boom") {
		t.Error("r did not clear the error overlay")
	}
	if !h.app.wtLoaded {
		t.Error("retry did not land a snapshot")
	}

	// Stale drops: old generation, wrong selection, old options.
	snapshot := func(mut func(*worktreeSnapshotMsg)) {
		m := worktreeSnapshotMsg{
			gen: h.app.gen, sel: rowWorktree, opts: h.app.optsFingerprint(),
			entries: []git.WtEntry{{Cat: git.WtUntracked, Path: "bogus.txt"}},
		}
		mut(&m)
		h.send(m)
	}
	_, hasBogus := h.wtFileRow("?", "bogus.txt")
	snapshot(func(m *worktreeSnapshotMsg) { m.gen = h.app.gen - 1 })
	if _, ok := h.wtFileRow("?", "bogus.txt"); ok || hasBogus {
		t.Error("stale-generation snapshot was applied")
	}
	snapshot(func(m *worktreeSnapshotMsg) { m.sel = rowCommit })
	if _, ok := h.wtFileRow("?", "bogus.txt"); ok {
		t.Error("wrong-selection snapshot was applied")
	}
	snapshot(func(m *worktreeSnapshotMsg) { m.opts = "ws=false ctx=9 fp=false wd=true" })
	if _, ok := h.wtFileRow("?", "bogus.txt"); ok {
		t.Error("stale-options snapshot was applied")
	}
}

// An untracked entry that changes type between polls (here: a dangling
// symlink, never read through) keeps its row and shows the explicit
// per-file note instead of content or silence.
func TestWorktreeRowUntrackedPlaceholder(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	p := filepath.Join(h.repo.Root, "scratch", "notes.txt")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	// A dangling symlink: Lstat sees a link, the target does not exist;
	// the read never follows it and reports the target instead.
	if err := os.Symlink("/nonexistent-target-xyz", p); err != nil {
		t.Fatal(err)
	}
	h.press("r")
	all := h.detailText()
	if !strings.Contains(all, "scratch/notes.txt") {
		t.Fatal("the entry vanished entirely instead of showing a placeholder")
	}
	if !strings.Contains(all, "link → /nonexistent-target-xyz") {
		t.Errorf("symlink entry missing its link note:\n%s", all)
	}
}
