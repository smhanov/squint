package model

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/smhanov/squint/internal/git"
	"github.com/smhanov/squint/internal/git/testfixture"
)

// TestWorktreeRowFirstCheckIsImmediate is the startup contract for a
// dirty worktree: Init must issue the first change check without waiting
// for the poll interval, so the synthetic row — not HEAD — holds the
// initial selection as soon as the app paints. The interval is set to an
// hour here, so only an immediate check can deliver a worktreePollMsg.
func TestWorktreeRowFirstCheckIsImmediate(t *testing.T) {
	setPollInterval(t, time.Hour)

	root := testfixture.New(t, testfixture.Basic)
	// staged edit of src/app.go
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"staged edit\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	// unstaged edit of a different file
	writeTreeFile(t, root, "tools/run.sh", "#!/bin/sh\nexec ./app --debug\n")
	// untracked file
	writeTreeFile(t, root, "scratch/notes.txt", "untracked note\n")

	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	appM := New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	appM = update(t, appM, tea.WindowSizeMsg{Width: 120, Height: 40})

	// Drive Init's real command batch, feeding every message back through
	// Update, exactly like the live poll test in worktree_poll_test.go.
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
		next, cmd := appM.Update(msg)
		appM = next.(App)
		run(cmd)
	}

	start := time.Now()
	run(appM.Init())

	// The first check must land well before the one-hour interval. A
	// timer-bound Init cannot deliver this message inside the bound.
	sawPoll := false
	for !sawPoll {
		select {
		case msg := <-msgs:
			if _, ok := msg.(worktreePollMsg); ok {
				sawPoll = true
			}
			handle(msg)
		case <-time.After(2 * time.Second):
			t.Fatal("no worktreePollMsg within 2s with a 1h interval: the first check is timer-bound")
		}
	}
	t.Logf("first worktree check landed after %s with a 1h interval", time.Since(start))

	// Let the commit list and status land so the startup frame is whole.
	deadline := time.Now().Add(10 * time.Second)
	for (appM.commitsLoading || appM.statusLoading) && time.Now().Before(deadline) {
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if appM.commitsLoading || appM.statusLoading {
		t.Fatal("startup loads did not settle")
	}
	if appM.selKind != rowWorktree {
		t.Fatalf("initial selection = %v, want the synthetic row", appM.selKind)
	}
	if first := strings.SplitN(appM.commitsView.View(), "\n", 2)[0]; !strings.Contains(first, "Uncommitted changes") {
		t.Errorf("first commits row = %q, want the synthetic row", first)
	}
	for _, want := range []struct{ marker, path string }{
		{"S", "src/app.go"},
		{"W", "tools/run.sh"},
		{"?", "scratch/notes.txt"},
	} {
		found := false
		for _, r := range appM.files {
			if r.key.wt && r.key.cat.Marker() == want.marker && r.entry.Path == want.path {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("files pane missing %s row for %s", want.marker, want.path)
		}
	}
}
