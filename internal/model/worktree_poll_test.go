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
	"github.com/smhanov/squint/internal/watch"
)

// TestWorktreeRowPollUntrackedContentChange is the end-to-end guard for
// the real two-second poll cadence: a dirty tree with an untracked file
// settles into the synthetic row, then an append to that file — which
// leaves the status output byte-identical and moves only the file's
// stat — must be caught by the fingerprint poll and re-read by the
// snapshot. It drives the real tea.Cmd cycle (timer arm, re-arm, and
// generation-guarded snapshot) at the production interval rather than
// feeding synthetic poll messages.
func TestWorktreeRowPollUntrackedContentChange(t *testing.T) {
	oldW, oldP := watch.DebounceInterval, watch.PollInterval
	watch.DebounceInterval, watch.PollInterval = 20*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { watch.DebounceInterval, watch.PollInterval = oldW, oldP })

	root := t.TempDir()
	testfixture.Git(t, root, "init", "-q", "-b", "main")
	testfixture.Git(t, root, "config", "user.name", "Smoke")
	testfixture.Git(t, root, "config", "user.email", "smoke@example.com")
	writeTreeFile(t, root, "README.md", "# smoke\n")
	writeTreeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n")
	writeTreeFile(t, root, "tools/run.sh", "#!/bin/sh\necho run\n")
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "initial")

	// staged edit of src/app.go
	app := filepath.Join(root, "src", "app.go")
	b, err := os.ReadFile(app)
	if err != nil {
		t.Fatal(err)
	}
	writeTreeFile(t, root, "src/app.go", strings.Replace(string(b), `println("hello")`, `println("staged edit")`, 1))
	testfixture.Git(t, root, "add", "src/app.go")
	// unstaged edits: src/app.go and tools/run.sh
	b, _ = os.ReadFile(app)
	writeTreeFile(t, root, "src/app.go", strings.Replace(string(b), `println("staged edit")`, `println("unstaged edit")`, 1))
	writeTreeFile(t, root, "tools/run.sh", "#!/bin/sh\necho run\necho unstaged\n")
	// untracked file
	writeTreeFile(t, root, "scratch/notes.txt", "note one\noriginal line\n")

	repo, err := git.DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	appM := New(Config{
		RepoName: "demo", HasCommits: true, Repo: repo, Watch: true,
		Now: func() time.Time { return pinnedNow }, NoAnimations: true,
	})
	appM = update(t, appM, tea.WindowSizeMsg{Width: 120, Height: 40})
	defer appM.watcher.Close()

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
	run(appM.Init())

	// Settle: wait until the untracked file's content is on screen.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(appDetailText(appM), "original line") {
			break
		}
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !strings.Contains(appDetailText(appM), "original line") {
		t.Fatal("dirty view never settled")
	}

	// Append to the untracked file: the status output is unchanged, only
	// the file's stat moves, so only the fingerprint can catch it.
	full := filepath.Join(root, "scratch", "notes.txt")
	b, err = os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, append(b, []byte("appended line\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(appDetailText(appM), "appended line") {
			return
		}
		select {
		case msg := <-msgs:
			handle(msg)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("append to the untracked file was not picked up within 12s of polling")
}
