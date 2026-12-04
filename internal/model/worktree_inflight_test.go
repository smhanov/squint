package model

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/git/testfixture"
)

// unstartedDirtyHarness builds the dirty Basic fixture and a sized model
// whose Init has not run, so a test can land Init's messages in the
// order it chooses and hold individual reads back mid-flight.
func unstartedDirtyHarness(t *testing.T) *harness {
	t.Helper()
	setPollInterval(t, 5*time.Millisecond)
	root := testfixture.New(t, testfixture.Basic)
	dirtyBasic(t, root)
	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatalf("discover fixture repo: %v", err)
	}
	h := &harness{t: t, repo: repo}
	h.app = New(Config{
		RepoName:     "demo",
		HasCommits:   true,
		Repo:         repo,
		Now:          func() time.Time { return pinnedNow },
		NoAnimations: true,
	})
	h.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	return h
}

// TestWorktreeRowListLandingAdoptsInFlightRead pins the startup overlap
// the immediate first check creates: the check lands before the commit
// list and schedules the row's snapshot read; when the list then lands
// with the row selected, it must adopt that read as its fan-out rather
// than start a second one — two reads of one state race, and the older
// landing last would pair stale content with a fresh fingerprint.
func TestWorktreeRowListLandingAdoptsInFlightRead(t *testing.T) {
	h := unstartedDirtyHarness(t)

	// The commit list is read but its message held back, so the check
	// lands first.
	listMsg := h.app.loadCommitsCmd()()

	// Init's immediate check lands: the row takes the selection and its
	// snapshot read is held back, as a slow read would be.
	entries, fp, err := git.WorktreePoll(t.Context(), h.repo, h.app.cfg.Paths)
	if err != nil {
		t.Fatalf("WorktreePoll: %v", err)
	}
	held := h.sendNoExec(worktreePollMsg{seq: h.app.globalSeq, entries: entries, fp: fp})
	if h.app.selKind != rowWorktree || !h.app.wtLoading || h.app.wtLoaded {
		t.Fatalf("after the first check: sel=%v loading=%v loaded=%v, want row selected with its read in flight",
			h.app.selKind, h.app.wtLoading, h.app.wtLoaded)
	}

	// The list lands while that read is in flight. It must not start a
	// second read: nothing may land while the first is still held.
	h.exec(h.sendNoExec(listMsg))
	if len(h.app.commits) == 0 {
		t.Fatal("commit list did not land")
	}
	if h.app.wtLoaded || !h.app.wtLoading {
		t.Fatalf("the list landing started a second snapshot read: loaded=%v loading=%v, want the held read still in flight",
			h.app.wtLoaded, h.app.wtLoading)
	}

	// The held read lands once and fills the panes.
	h.exec(held)
	if h.app.selKind != rowWorktree {
		t.Fatalf("selection after the read landed = %v, want the row", h.app.selKind)
	}
	if h.app.wtLoading || !h.app.wtLoaded {
		t.Fatalf("after the read landed: loading=%v loaded=%v", h.app.wtLoading, h.app.wtLoaded)
	}
	if !strings.Contains(h.detailText(), "Uncommitted changes") {
		t.Error("detail pane does not show the worktree view after the read landed")
	}
}

// TestWorktreeRowLoadingPlaceholders pins the pending projection: while
// the row's first snapshot is still on its way, every file section says
// it is loading instead of claiming its patch is missing; once the read
// lands, the notes give way to the real sections.
func TestWorktreeRowLoadingPlaceholders(t *testing.T) {
	h := unstartedDirtyHarness(t)

	// The commit list is read but its message held back, so the check
	// lands first and the row's snapshot read is held mid-flight.
	listMsg := h.app.loadCommitsCmd()()
	entries, fp, err := git.WorktreePoll(t.Context(), h.repo, h.app.cfg.Paths)
	if err != nil {
		t.Fatalf("WorktreePoll: %v", err)
	}
	held := h.sendNoExec(worktreePollMsg{seq: h.app.globalSeq, entries: entries, fp: fp})
	if h.app.selKind != rowWorktree || !h.app.wtLoading || h.app.wtLoaded {
		t.Fatalf("after the first check: sel=%v loading=%v loaded=%v, want row selected with its read in flight",
			h.app.selKind, h.app.wtLoading, h.app.wtLoaded)
	}

	// Every projected section is pending, so every file note says so.
	if len(h.app.detail.wt) == 0 {
		t.Fatal("pending row projected no file sections")
	}
	for _, sec := range h.app.detail.wt {
		for _, f := range sec.files {
			if f.fd.Note != "loading…" {
				t.Errorf("%s: pending note = %q, want loading…", f.key.path, f.fd.Note)
			}
		}
	}
	text := h.detailText()
	if !strings.Contains(text, "loading…") {
		t.Error("pending detail pane has no loading… note")
	}
	for _, settled := range []string{
		"no staged patch available",
		"no unstaged patch available",
		"no untracked content available",
	} {
		if strings.Contains(text, settled) {
			t.Errorf("pending detail pane claims %q", settled)
		}
	}

	// The held list landing adopts that read rather than replacing it.
	h.exec(h.sendNoExec(listMsg))

	// The snapshot lands: every section carries real content, no note.
	h.exec(held)
	if h.app.wtLoading || !h.app.wtLoaded {
		t.Fatalf("after the read landed: loading=%v loaded=%v", h.app.wtLoading, h.app.wtLoaded)
	}
	for _, sec := range h.app.detail.wt {
		for _, f := range sec.files {
			if f.fd.Note != "" {
				t.Errorf("%s: settled note = %q, want content", f.key.path, f.fd.Note)
			}
		}
	}
	text = h.detailText()
	if !strings.Contains(text, "Uncommitted changes") || !strings.Contains(text, "untracked note") {
		t.Error("settled detail pane does not show the worktree content")
	}
}

// TestWorktreeRowRefreshDuringInFlightRead covers r pressed while a
// poll-scheduled reload is still in flight. The refresh's generation bump
// stales that read, so it can never land; r must issue its own read rather
// than skip because a read is nominally in flight — otherwise the view
// stays in its loading state until the tree changes again. The staled read
// landing afterwards, with older content, must drop.
func TestWorktreeRowRefreshDuringInFlightRead(t *testing.T) {
	h := dirtyHarness(t, testfixture.Basic)
	oldEntries, oldContent := h.app.wtEntries, h.app.wtContent

	// A poll sees a change and schedules a reload; that read is held
	// back, and the tree moves again before it could land.
	held := h.sendNoExec(worktreePollMsg{seq: h.app.globalSeq, entries: oldEntries, fp: h.app.wtFP + "-moved"})
	if !h.app.wtLoading {
		t.Fatal("a changed poll did not schedule a reload")
	}
	staledGen := h.app.gen
	writeTreeFile(t, h.repo.Root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"refreshed mid-flight\")\n}\n")

	// r must re-read now: the held read is staled by the generation bump.
	h.press("r")
	if h.app.wtLoading {
		t.Fatal("r left the worktree view loading: it skipped its read because a staled one was in flight")
	}
	if !strings.Contains(h.detailText(), "refreshed mid-flight") {
		t.Error("r did not re-read the worktree content")
	}

	// The staled read lands last carrying its older content: dropped,
	// the refreshed view stays.
	h.send(worktreeSnapshotMsg{
		gen: staledGen, sel: rowWorktree, opts: h.app.wtOptsFP,
		entries: oldEntries, set: oldContent, fp: h.app.wtFP,
	})
	if !strings.Contains(h.detailText(), "refreshed mid-flight") {
		t.Error("a staled read landing last overwrote the refreshed content")
	}
	if h.app.wtLoading {
		t.Error("a staled read landing last left the view loading")
	}

	// The real held command lands late too (its timer, then its read
	// under the staled generation): equally harmless.
	h.exec(held)
	if !strings.Contains(h.detailText(), "refreshed mid-flight") {
		t.Error("the held read landing late overwrote the refreshed content")
	}
	if h.app.wtLoading || !h.app.wtLoaded {
		t.Errorf("after the held read landed: loading=%v loaded=%v", h.app.wtLoading, h.app.wtLoaded)
	}
}
