package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/smhanov/squint/internal/diff"
	"github.com/smhanov/squint/internal/git/testfixture"
)

// zeroSHA1 is the all-zero absence marker of a 40-character object ID.
const zeroSHA1 = "0000000000000000000000000000000000000000"

// sha1Like / sha256Like stand in for real object IDs in parse tests.
const (
	sha1Like   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha256Like = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func wtContext() context.Context { return context.Background() }

func wtRepo(t *testing.T) (*Repo, string) {
	t.Helper()
	root := testfixture.New(t, testfixture.Basic)
	repo, err := DiscoverRepo(root)
	if err != nil {
		t.Fatalf("DiscoverRepo: %v", err)
	}
	return repo, root
}

// writeFile creates root/rel with content, making parent directories.
func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitAllowFail runs git in root under the fixture's deterministic
// environment, tolerating a non-zero exit (a conflicted merge is the
// case in point).
func gitAllowFail(t *testing.T, root string, args ...string) string {
	t.Helper()
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	full := append([]string{
		"-c", "commit.gpgsign=false",
		"-c", "core.autocrlf=false",
	}, args...)
	cmd := exec.Command(bin, full...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Squint Fixture",
		"GIT_AUTHOR_EMAIL=fixture@squint.test",
		"GIT_COMMITTER_NAME=Squint Fixture",
		"GIT_COMMITTER_EMAIL=fixture@squint.test",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_PAGER=cat",
	)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// mergeConflict leaves an unresolved content conflict on README.md in
// root's current branch.
func mergeConflict(t *testing.T, root string) {
	t.Helper()
	testfixture.Git(t, root, "checkout", "-q", "-b", "conflict-branch")
	writeFile(t, root, "README.md", "branch side of the conflict\n")
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "branch edit")
	testfixture.Git(t, root, "checkout", "-q", "main")
	writeFile(t, root, "README.md", "main side of the conflict\n")
	testfixture.Git(t, root, "add", "-A")
	testfixture.Git(t, root, "commit", "-q", "-m", "main edit")
	out := gitAllowFail(t, root, "merge", "--no-commit", "--no-ff", "conflict-branch")
	if !strings.Contains(out, "CONFLICT") {
		t.Fatalf("expected a conflicted merge, got: %s", out)
	}
}

// ---------- parseWtStatus: crafted records ----------

func TestParseWtStatus(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []WtEntry
	}{
		{
			name: "clean with branch headers",
			raw:  "# branch.oid " + sha1Like + "\x00# branch.head main\x00",
		},
		{
			name: "unborn branch header is skipped",
			raw:  "# branch.head main\x00# branch.ui.initial\x00",
		},
		{
			name: "staged modification",
			raw:  "1 M. N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " src/app.go\x00",
			want: []WtEntry{{
				Cat: WtStaged, XY: "M.", Sub: "N...", Path: "src/app.go",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "unstaged modification",
			raw:  "1 .M N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " src/app.go\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".M", Sub: "N...", Path: "src/app.go",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "staged and unstaged modification",
			raw:  "1 MM N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " src/app.go\x00",
			want: []WtEntry{
				{Cat: WtStaged, XY: "MM", Sub: "N...", Path: "src/app.go", IndexSHA: sha1Like, HeadSHA: sha1Like},
				{Cat: WtUnstaged, XY: "MM", Sub: "N...", Path: "src/app.go", IndexSHA: sha1Like, HeadSHA: sha1Like},
			},
		},
		{
			name: "staged rename carries the original path",
			raw:  "2 R. N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " R100 moved.txt\x00old.txt\x00",
			want: []WtEntry{{
				Cat: WtStaged, XY: "R.", Sub: "N...", Path: "moved.txt", Orig: "old.txt",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "unstaged rename",
			raw:  "2 .R N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " R100 new name.txt\x00orig name.txt\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".R", Sub: "N...", Path: "new name.txt", Orig: "orig name.txt",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "staged add has no HEAD blob",
			raw:  "1 A. N... 000000 100644 100644 " + zeroSHA1 + " " + sha1Like + " new.txt\x00",
			want: []WtEntry{{
				Cat: WtStaged, XY: "A.", Sub: "N...", Path: "new.txt",
				IndexSHA: sha1Like, HeadSHA: zeroSHA1,
			}},
		},
		{
			name: "intent-to-add is an unstaged add",
			raw:  "1 .A N... 000000 000000 100644 " + zeroSHA1 + " " + zeroSHA1 + " intent.txt\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".A", Sub: "N...", Path: "intent.txt",
				IndexSHA: zeroSHA1, HeadSHA: zeroSHA1,
			}},
		},
		{
			name: "staged delete with the worktree copy untracked",
			raw:  "1 D. N... 100644 000000 000000 " + sha1Like + " " + zeroSHA1 + " gone.txt\x00? gone.txt\x00",
			want: []WtEntry{
				{Cat: WtStaged, XY: "D.", Sub: "N...", Path: "gone.txt", IndexSHA: zeroSHA1, HeadSHA: sha1Like},
				{Cat: WtUntracked, Path: "gone.txt"},
			},
		},
		{
			name: "unmerged path",
			raw: "u UU N... 100644 100644 100644 100644 " +
				strings.Repeat("b", 40) + " " + strings.Repeat("c", 40) + " " + strings.Repeat("d", 40) +
				" shared.txt\x00",
			want: []WtEntry{{
				Cat: WtUnmerged, XY: "UU", Sub: "N...", Path: "shared.txt",
				// h1 is the HEAD side, h3 the worktree side.
				IndexSHA: strings.Repeat("d", 40),
				HeadSHA:  strings.Repeat("b", 40),
			}},
		},
		{
			name: "untracked files, including a leading dash",
			raw:  "? plain.txt\x00? -dash.txt\x00? dir/nested.txt\x00",
			want: []WtEntry{
				{Cat: WtUntracked, Path: "plain.txt"},
				{Cat: WtUntracked, Path: "-dash.txt"},
				{Cat: WtUntracked, Path: "dir/nested.txt"},
			},
		},
		{
			name: "path with tab newline quote and space",
			raw: "1 .M N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " " +
				"a\tb\nc\"d e.txt\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".M", Sub: "N...", Path: "a\tb\nc\"d e.txt",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "unicode path stays raw",
			raw:  "1 .M N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " 路径/文件.txt\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".M", Sub: "N...", Path: "路径/文件.txt",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "dirty submodule keeps its S sub-field",
			raw:  "1 .M S.M. 160000 160000 160000 " + sha1Like + " " + sha1Like + " sub\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".M", Sub: "S.M.", Path: "sub",
				IndexSHA: sha1Like, HeadSHA: sha1Like,
			}},
		},
		{
			name: "sha-256 object IDs parse",
			raw:  "1 .M N... 100644 100644 100644 " + sha256Like + " " + sha256Like + " f.txt\x00",
			want: []WtEntry{{
				Cat: WtUnstaged, XY: ".M", Sub: "N...", Path: "f.txt",
				IndexSHA: sha256Like, HeadSHA: sha256Like,
			}},
		},
		{
			name: "clean records and malformed records are skipped",
			raw: "1 .. N... 100644 100644 100644 " + sha1Like + " " + sha1Like + " clean.txt\x00" +
				"1 M\x00" + // too short
				"x odd.txt\x00" + // unknown record
				"\x00" + // empty record
				"? real.txt\x00",
			want: []WtEntry{{Cat: WtUntracked, Path: "real.txt"}},
		},
		{
			name: "untracked path that looks like a record",
			raw:  "? 1 M. looks-like-record.txt\x00",
			want: []WtEntry{{Cat: WtUntracked, Path: "1 M. looks-like-record.txt"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseWtStatus([]byte(tt.raw))
			if len(got) != len(tt.want) {
				t.Fatalf("got %d entries, want %d: %#v", len(got), len(tt.want), got)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("entry %d = %#v, want %#v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestWtEntryLetter(t *testing.T) {
	tests := []struct {
		e    WtEntry
		want byte
	}{
		{WtEntry{Cat: WtStaged, XY: "MD"}, 'M'},
		{WtEntry{Cat: WtStaged, XY: "R."}, 'R'},
		{WtEntry{Cat: WtUnstaged, XY: "MR"}, 'R'},
		{WtEntry{Cat: WtUnstaged, XY: ".A"}, 'A'},
		{WtEntry{Cat: WtUnmerged, XY: "UU"}, 'U'},
		{WtEntry{Cat: WtUntracked}, 'A'},
	}
	for i, tt := range tests {
		if got := tt.e.Letter(); got != tt.want {
			t.Errorf("case %d: Letter() = %c, want %c", i, got, tt.want)
		}
	}
}

// ---------- WtStatus against real git ----------

func TestWtStatusClean(t *testing.T) {
	repo, _ := wtRepo(t)
	entries, raw, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("clean fixture: got %d entries, want 0", len(entries))
	}
	if !strings.Contains(string(raw), "# branch.head main") {
		t.Errorf("raw status missing the branch header: %q", raw)
	}
}

func TestWtStatusStagedAndUnstaged(t *testing.T) {
	repo, root := wtRepo(t)

	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"staged\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"staged and more\")\n}\n")
	writeFile(t, root, "tools/run.sh", "#!/bin/sh\nexec ./app --staged-flag\n")
	testfixture.Git(t, root, "add", "tools/run.sh")

	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}

	var staged, unstaged []WtEntry
	for _, e := range entries {
		switch e.Cat {
		case WtStaged:
			staged = append(staged, e)
		case WtUnstaged:
			unstaged = append(unstaged, e)
		}
	}
	// app.go is dirty on both sides: one entry per category.
	if len(staged) != 2 || len(unstaged) != 1 {
		t.Fatalf("staged = %d, unstaged = %d, want 2/1: %#v", len(staged), len(unstaged), entries)
	}
	byPath := map[string]WtEntry{}
	for _, e := range entries {
		byPath[e.Cat.String()+e.Path] = e
	}
	appStaged := byPath["stagedsrc/app.go"]
	if appStaged.XY != "MM" || appStaged.Letter() != 'M' {
		t.Errorf("app.go staged = %+v, want XY MM", appStaged)
	}
	appUnstaged := byPath["unstagedsrc/app.go"]
	if appUnstaged.XY != "MM" {
		t.Errorf("app.go unstaged = %+v, want XY MM", appUnstaged)
	}
	runStaged := byPath["stagedtools/run.sh"]
	if runStaged.Letter() != 'M' {
		t.Errorf("run.sh staged = %+v, want a modification", runStaged)
	}
}

func TestWtStatusDeleteRenameAdd(t *testing.T) {
	repo, root := wtRepo(t)

	testfixture.Git(t, root, "rm", "-q", "--cached", "src/renderer/canvas.go")
	testfixture.Git(t, root, "mv", "tools/run.sh", "tools/run2.sh")
	writeFile(t, root, "fresh.txt", "new file\n")

	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}

	var rename *WtEntry
	for i := range entries {
		e := &entries[i]
		if e.Cat == WtStaged && e.XY == "R." {
			rename = e
		}
	}
	if rename == nil {
		t.Fatalf("staged rename missing from %#v", entries)
	}
	if rename.Path != "tools/run2.sh" || rename.Orig != "tools/run.sh" {
		t.Errorf("rename = %q <- %q, want tools/run2.sh <- tools/run.sh", rename.Path, rename.Orig)
	}

	byKey := map[string]WtEntry{}
	for _, e := range entries {
		byKey[e.Cat.String()+e.Path] = e
	}
	del := byKey["stagedsrc/renderer/canvas.go"]
	if del.Letter() != 'D' {
		t.Errorf("staged delete = %+v, want letter D", del)
	}
	untracked := byKey["untrackedfresh.txt"]
	if untracked.Cat != WtUntracked {
		t.Errorf("fresh.txt = %+v, want untracked", untracked)
	}
}

func TestWtStatusIgnoredAndUntracked(t *testing.T) {
	repo, root := wtRepo(t)

	// "hidden.txt" matches at any depth, so only that file is ignored.
	writeFile(t, root, ".gitignore", "hidden.txt\n")
	writeFile(t, root, "scratch/hidden.txt", "ignored\n")
	writeFile(t, root, "scratch/visible.txt", "not ignored\n")
	writeFile(t, root, "bin/blob.bin", "\x00\x01\x02binary\n")

	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		if e.Cat == WtUntracked {
			paths[e.Path] = true
		}
	}
	if paths["scratch/hidden.txt"] {
		t.Error("ignored file listed as untracked")
	}
	if !paths["scratch/visible.txt"] || !paths["bin/blob.bin"] || !paths[".gitignore"] {
		t.Errorf("untracked set = %v, want visible.txt, blob.bin, .gitignore", paths)
	}
}

func TestWtStatusUnmerged(t *testing.T) {
	repo, root := wtRepo(t)
	mergeConflict(t, root)

	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	var unmerged []WtEntry
	for _, e := range entries {
		if e.Cat == WtUnmerged {
			unmerged = append(unmerged, e)
		}
	}
	if len(unmerged) != 1 || unmerged[0].Path != "README.md" {
		t.Fatalf("unmerged = %#v, want exactly README.md", unmerged)
	}
}

func TestWtStatusIntentToAdd(t *testing.T) {
	repo, root := wtRepo(t)

	writeFile(t, root, "intent.txt", "planned\n")
	testfixture.Git(t, root, "add", "-N", "intent.txt")

	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	for _, e := range entries {
		if e.Path == "intent.txt" {
			if e.Cat != WtUnstaged || e.XY != ".A" || e.Letter() != 'A' {
				t.Fatalf("intent-to-add = %+v, want an unstaged add", e)
			}
			return
		}
	}
	t.Fatalf("intent.txt missing from %#v", entries)
}

func TestWtStatusDetached(t *testing.T) {
	repo, root := wtRepo(t)
	head := strings.TrimSpace(testfixture.Git(t, root, "rev-parse", "HEAD"))
	testfixture.Git(t, root, "checkout", "-q", head)

	writeFile(t, root, "detached.txt", "edit on detached head\n")
	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus on a detached HEAD: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "detached.txt" {
		t.Fatalf("detached entries = %#v, want detached.txt", entries)
	}
}

func TestWtStatusSHA256(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sha256")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	testfixture.Git(t, root, "init", "-q", "--object-format=sha256", ".")
	testfixture.Git(t, root, "symbolic-ref", "HEAD", "refs/heads/main")
	writeFile(t, root, "f.txt", "one\n")
	testfixture.Git(t, root, "add", "f.txt")
	testfixture.Git(t, root, "commit", "-q", "-m", "first")
	writeFile(t, root, "f.txt", "two\n")

	repo, err := DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "f.txt" {
		t.Fatalf("entries = %#v, want f.txt", entries)
	}
	if len(entries[0].IndexSHA) != 64 || len(entries[0].HeadSHA) != 64 {
		t.Errorf("sha256 hashes = %q / %q, want 64 chars each",
			entries[0].IndexSHA, entries[0].HeadSHA)
	}
}

func TestWtStatusLinkedWorktree(t *testing.T) {
	root := testfixture.New(t, testfixture.Basic)
	link := filepath.Join(filepath.Dir(root), "linked-wt")
	testfixture.Git(t, root, "worktree", "add", "-q", link)
	defer testfixture.Git(t, root, "worktree", "remove", "--force", link)

	writeFile(t, link, "README.md", "edit from the linked worktree\n")

	repo, err := DiscoverRepo(link)
	if err != nil {
		t.Fatalf("DiscoverRepo on a linked worktree: %v", err)
	}
	if repo.Root != link {
		t.Fatalf("repo root = %q, want %q", repo.Root, link)
	}
	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "README.md" {
		t.Fatalf("entries = %#v, want the linked worktree's README.md edit", entries)
	}
}

func TestWtStatusPathspec(t *testing.T) {
	repo, root := wtRepo(t)

	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"unstaged\")\n}\n")
	writeFile(t, root, "tools/run.sh", "#!/bin/sh\nexec ./app --extra\n")
	testfixture.Git(t, root, "add", "tools/run.sh")
	writeFile(t, root, "loose.txt", "root untracked\n")
	writeFile(t, root, "src/nested.txt", "src untracked\n")

	// A directory pathspec scopes every category, untracked included.
	entries, _, err := WtStatus(wtContext(), repo, []string{"src"})
	if err != nil {
		t.Fatalf("WtStatus with pathspec: %v", err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	if len(entries) != 2 || !paths["src/app.go"] || !paths["src/nested.txt"] {
		t.Fatalf("pathspec src: entries = %#v, want app.go and nested.txt only", entries)
	}

	// Magic pathspecs pass through and apply the same scoping.
	entries, _, err = WtStatus(wtContext(), repo, []string{":(glob)**/*.go"})
	if err != nil {
		t.Fatalf("WtStatus with a magic pathspec: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "src/app.go" {
		t.Fatalf("magic pathspec: entries = %#v, want src/app.go only", entries)
	}
}

// ---------- read-only discipline ----------

// worktreeSnapshot captures everything the read-only contract must
// preserve: the index's logical and raw bytes, every worktree file's
// content and mtime, and the object store's file list.
func worktreeSnapshot(t *testing.T, root string) (string, []byte, map[string][3]string, []string) {
	t.Helper()
	index := testfixture.Git(t, root, "ls-files", "-s")
	rawIndex, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string][3]string{}
	err = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if fi.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		files[filepath.ToSlash(rel)] = [3]string{
			fi.ModTime().UTC().Format(time.RFC3339Nano),
			fmt.Sprint(fi.Size()),
			hex.EncodeToString(sum[:]),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	objs := []string{}
	gitDir := filepath.Join(root, ".git")
	err = filepath.Walk(gitDir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(gitDir, p)
		objs = append(objs, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(objs)
	return index, rawIndex, files, objs
}

func TestWtCommandsDoNotMutate(t *testing.T) {
	repo, root := wtRepo(t)

	// A rich dirty state: staged, unstaged, untracked (text + binary +
	// symlink), and an in-place dirty file the fingerprint will read.
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"mutated\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"mutated twice\")\n}\n")
	writeFile(t, root, "loose.txt", "untracked\n")
	writeFile(t, root, "bin/blob.bin", "\x00\x01binary-ish\n")
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink("loose.txt", link); err != nil {
		t.Fatal(err)
	}

	index, rawIndex, files, objs := worktreeSnapshot(t, root)

	ctx := wtContext()
	if _, _, err := WtStatus(ctx, repo, nil); err != nil {
		t.Fatalf("WtStatus: %v", err)
	}
	if _, err := WtStagedPatch(ctx, repo, DefaultDiffOpts, nil); err != nil {
		t.Fatalf("WtStagedPatch: %v", err)
	}
	if _, err := WtUnstagedPatch(ctx, repo, DefaultDiffOpts, nil); err != nil {
		t.Fatalf("WtUnstagedPatch: %v", err)
	}
	entries, raw, err := WtStatus(ctx, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WtSections(ctx, repo, DefaultDiffOpts, nil, entries); err != nil {
		t.Fatalf("WtSections: %v", err)
	}
	if _, err := WtFingerprint(ctx, repo, raw, entries); err != nil {
		t.Fatalf("WtFingerprint: %v", err)
	}
	if _, _, err := WorktreePoll(ctx, repo, nil); err != nil {
		t.Fatalf("WorktreePoll: %v", err)
	}
	if _, _, _, err := WorktreeSnapshot(ctx, repo, DefaultDiffOpts, nil); err != nil {
		t.Fatalf("WorktreeSnapshot: %v", err)
	}

	index2, rawIndex2, files2, objs2 := worktreeSnapshot(t, root)
	if index != index2 {
		t.Error("the logical index changed: git commands must not rewrite tracked index entries")
	}
	if !bytes.Equal(rawIndex, rawIndex2) {
		t.Error("the raw index bytes changed: git commands must not rewrite the index file")
	}
	if len(files) != len(files2) {
		t.Fatalf("worktree file count %d -> %d", len(files), len(files2))
	}
	for p, a := range files {
		b, ok := files2[p]
		if !ok {
			t.Errorf("worktree file %s disappeared", p)
			continue
		}
		if a != b {
			t.Errorf("worktree file %s changed: %v -> %v", p, a, b)
		}
	}
	if !slicesEqual(objs, objs2) {
		t.Error("the object store changed: git commands must not write objects")
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------- fingerprint ----------

func TestWtFingerprintStable(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"dirty\")\n}\n")
	writeFile(t, root, "loose.txt", "untracked\n")

	_, fp1, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	_, fp2, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if fp1 != fp2 {
		t.Errorf("unchanged worktree: fingerprint moved %s -> %s", fp1, fp2)
	}
}

func TestWtFingerprintDetectsInPlaceEdit(t *testing.T) {
	repo, root := wtRepo(t)
	app := filepath.Join(root, "src/app.go")
	orig, err := os.ReadFile(app)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(app, orig, 0o644) // make it dirty with known content
	mtime := time.Now()
	_ = os.Chtimes(app, mtime, mtime)

	_, fp1, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}

	// Same size, different bytes, mtime restored to the cached value:
	// the status output is byte-identical, only the content hash moves.
	edited := make([]byte, len(orig))
	copy(edited, orig)
	edited[len(edited)-4] = 'Z' // "main" -> "Zain" style, size unchanged
	_ = os.WriteFile(app, edited, 0o644)
	_ = os.Chtimes(app, mtime, mtime)

	_, fp2, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if fp1 == fp2 {
		t.Error("same-size in-place edit with restored mtime was not detected")
	}
}

func TestWtFingerprintDetectsUntrackedEdit(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "loose.txt", "v1\n")
	_, fp1, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	writeFile(t, root, "loose.txt", "v2 with different length\n")
	_, fp2, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if fp1 == fp2 {
		t.Error("in-place edit of an untracked file was not detected")
	}
}

func TestWtFingerprintDetectsStaging(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"to stage\")\n}\n")
	_, fp1, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	testfixture.Git(t, root, "add", "src/app.go")
	_, fp2, err := WorktreePoll(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if fp1 == fp2 {
		t.Error("staging a change did not move the fingerprint")
	}
}

// ---------- untracked rendering ----------

func untrackedEntries(paths ...string) []WtEntry {
	out := make([]WtEntry, len(paths))
	for i, p := range paths {
		out[i] = WtEntry{Cat: WtUntracked, Path: p}
	}
	return out
}

func TestWtUntrackedText(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "notes/plan.txt", "alpha\nbeta\ngamma\n")

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("notes/plan.txt"), false)
	if len(got) != 1 {
		t.Fatalf("got %d diffs, want 1", len(got))
	}
	fd := got[0]
	if !fd.NewFile || fd.Deleted || fd.Binary {
		t.Fatalf("flags: new=%v deleted=%v binary=%v", fd.NewFile, fd.Deleted, fd.Binary)
	}
	if len(fd.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1", len(fd.Hunks))
	}
	lines := fd.Hunks[0].Lines
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(lines))
	}
	want := []string{"alpha", "beta", "gamma"}
	for i, l := range lines {
		if l.Kind != diff.Add || l.Text != want[i] {
			t.Errorf("line %d = %s %q, want add %q", i, l.Kind, l.Text, want[i])
		}
	}
}

func TestWtUntrackedEmptyFile(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "empty.txt", "")

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("empty.txt"), false)
	if len(got) != 1 {
		t.Fatalf("got %d diffs, want 1", len(got))
	}
	fd := got[0]
	if !fd.NewFile || len(fd.Hunks) != 0 || fd.Note != "(empty file)" {
		t.Fatalf("empty file rendered as %+v (note %q), want no hunks and an empty-file note", fd, fd.Note)
	}
}

func TestWtUntrackedBinary(t *testing.T) {
	repo, root := wtRepo(t)
	body := []byte("\x00\x01\x02BINARY\xff\xfe\nmore\n")
	full := filepath.Join(root, "bin/blob.bin")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(full, body, 0o644)

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("bin/blob.bin"), false)
	if len(got) != 1 {
		t.Fatalf("got %d diffs, want 1", len(got))
	}
	fd := got[0]
	if !fd.Binary || fd.Size != int64(len(body)) || len(fd.Hunks) != 0 {
		t.Fatalf("binary rendered as %+v, want Binary with size %d and no hunks", fd, len(body))
	}
}

func TestWtUntrackedTruncated(t *testing.T) {
	repo, root := wtRepo(t)
	// 5 MiB of an 11-byte line: the per-file cap (1 MiB) cuts mid-line.
	line := "abcdefghij\n"
	body := bytes.Repeat([]byte(line), 1<<20/11*2) // ~2.3 MiB is enough
	full := filepath.Join(root, "big.txt")
	_ = os.WriteFile(full, body, 0o644)

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("big.txt"), false)
	if len(got) != 1 {
		t.Fatalf("got %d diffs, want 1", len(got))
	}
	fd := got[0]
	if !strings.Contains(fd.Note, "[content truncated]") {
		t.Fatalf("note = %q, want a truncation marker", fd.Note)
	}
	if len(fd.Hunks) != 1 {
		t.Fatalf("hunks = %d, want 1", len(fd.Hunks))
	}
	// The read stops at exactly 1 MiB; the final cut line is a partial
	// "abcdefghij" fragment.
	capBytes := int64(1 << 20)
	wantLines := capBytes/11 + 1
	if n := len(fd.Hunks[0].Lines); n != int(wantLines) {
		t.Errorf("lines = %d, want %d (the 1 MiB cap in 11-byte lines)", n, wantLines)
	}
}

func TestWtUntrackedBudget(t *testing.T) {
	repo, root := wtRepo(t)
	// 2 MiB per file: each one is cut by the 1 MiB per-file cap and
	// drains a third of the 3 MiB total budget.
	big := bytes.Repeat([]byte("x\n"), 1<<20)
	names := []string{"b0.txt", "b1.txt", "b2.txt", "small.txt"}
	for _, n := range names[:3] {
		_ = os.WriteFile(filepath.Join(root, n), big, 0o644)
	}
	_ = os.WriteFile(filepath.Join(root, "small.txt"), []byte("tiny\n"), 0o644)

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries(names...), false)
	if len(got) != 4 {
		t.Fatalf("got %d diffs, want 4", len(got))
	}
	for i := 0; i < 3; i++ {
		if !strings.Contains(got[i].Note, "[content truncated]") {
			t.Errorf("file %s: note = %q, want truncation", names[i], got[i].Note)
		}
	}
	if got[3].Note != "content not read (size budget)" {
		t.Errorf("file 3 = %q, want the budget note", got[3].Note)
	}
}

func TestWtUntrackedSymlink(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "target.txt", "the target's content\n")
	if err := os.MkdirAll(filepath.Join(root, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("adir", filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("link.txt", "dirlink"), false)
	if len(got) != 2 {
		t.Fatalf("got %d diffs, want 2", len(got))
	}
	byPath := map[string]diff.FileDiff{}
	for _, fd := range got {
		if len(fd.Hunks) != 0 || fd.Binary {
			t.Errorf("%s: symlinks must not be read into hunks: %+v", fd.Path, fd)
		}
		byPath[fd.Path] = fd
	}
	if byPath["link.txt"].Note != "link → target.txt" {
		t.Errorf("link.txt note = %q, want the target shown, target not read", byPath["link.txt"].Note)
	}
	if byPath["dirlink"].Note != "link → adir" {
		t.Errorf("dirlink note = %q, want the directory target", byPath["dirlink"].Note)
	}
}

func TestWtUntrackedFIFO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mkfifo")
	}
	repo, root := wtRepo(t)
	fifo := filepath.Join(root, "pipe.fifo")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	t.Cleanup(func() { os.Remove(fifo) }) //nolint:errcheck // best-effort cleanup

	// Git does not list FIFOs as untracked, so the entry is crafted the
	// way the parser would produce it from a status record.
	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("pipe.fifo"), false)
	if len(got) != 1 || got[0].Note != "special file — not read (fifo)" {
		t.Fatalf("fifo rendered as %+v, want the not-read placeholder", got)
	}
}

func TestWtUntrackedVanished(t *testing.T) {
	repo, _ := wtRepo(t)
	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("gone.txt"), false)
	if len(got) != 1 || got[0].Note != "file vanished before it could be read" {
		t.Fatalf("vanished file rendered as %+v, want the vanished placeholder", got)
	}
}

func TestWtUntrackedWordDiff(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "wd.txt", "one\n\ntwo\n")

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("wd.txt"), true)
	if len(got) != 1 {
		t.Fatalf("got %d diffs, want 1", len(got))
	}
	fd := got[0]
	if !fd.NewFile || len(fd.Hunks) != 1 {
		t.Fatalf("word-diff addition = %+v", fd)
	}
	lines := fd.Hunks[0].Lines
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(lines))
	}
	// Fully wrapped lines parse as pure adds carrying their segments.
	for _, i := range []int{0, 2} {
		l := lines[i]
		if l.Kind != diff.Add || len(l.Words) != 1 || l.Words[0].Kind != diff.SegAdd {
			t.Errorf("line %d = kind %s words %+v, want a pure add segment", i, l.Kind, l.Words)
		}
	}
	// The empty middle line is context, as git prints it bare.
	if lines[1].Kind != diff.Context || lines[1].Text != "" {
		t.Errorf("line 1 = kind %s text %q, want an empty context line", lines[1].Kind, lines[1].Text)
	}
}

func TestWtUntrackedOddNamesRoundTrip(t *testing.T) {
	repo, root := wtRepo(t)
	names := []string{
		"with space.txt",
		"tab\there.txt",
		"quo\"te.txt",
		"back\\slash.txt",
		"uni é.txt",
		"del\x7fx.txt",
		"new\nline.txt",
	}
	for _, n := range names {
		// A fixed single line: the odd name itself may hold newlines.
		writeFile(t, root, n, "content\n")
	}

	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries(names...), false)
	if len(got) != len(names) {
		t.Fatalf("got %d diffs, want %d", len(got), len(names))
	}
	gotByPath := map[string]diff.FileDiff{}
	for _, fd := range got {
		gotByPath[fd.Path] = fd
	}
	for _, n := range names {
		fd, ok := gotByPath[n]
		if !ok {
			t.Errorf("path %q did not round-trip (got %v)", n, mapKeys(gotByPath))
			continue
		}
		if !fd.NewFile || len(fd.Hunks) != 1 || len(fd.Hunks[0].Lines) != 1 {
			t.Errorf("%q: %+v, want one added line", n, fd)
		}
	}
}

func mapKeys(m map[string]diff.FileDiff) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestWtUntrackedSortedByRawPath(t *testing.T) {
	repo, root := wtRepo(t)
	for _, n := range []string{"z.txt", "a.txt", "m/n.txt"} {
		writeFile(t, root, n, "x\n")
	}
	got := WtUntrackedFiles(wtContext(), repo, untrackedEntries("z.txt", "m/n.txt", "a.txt"), false)
	want := []string{"a.txt", "m/n.txt", "z.txt"}
	for i, fd := range got {
		if fd.Path != want[i] {
			t.Errorf("order = %v, want %v", pathsOf(got), want)
		}
	}
}

func pathsOf(ds []diff.FileDiff) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Path
	}
	return out
}

// ---------- patch commands ----------

func TestWtStagedPatch(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"staged change\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")

	raw, err := WtStagedPatch(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WtStagedPatch: %v", err)
	}
	files := diff.ParseUnified(raw)
	if len(files) != 1 || files[0].Path != "src/app.go" {
		t.Fatalf("staged patch parsed as %+v, want the single app.go diff", files)
	}
	var sawAdd, sawDel bool
	for _, l := range files[0].Hunks[0].Lines {
		switch l.Kind {
		case diff.Add:
			sawAdd = true
		case diff.Del:
			sawDel = true
		}
	}
	if !sawAdd || !sawDel {
		t.Error("staged modification must carry both added and removed lines")
	}
}

func TestWtStagedPatchBinarySize(t *testing.T) {
	repo, root := wtRepo(t)
	body := []byte("\x00\x01\x02staged binary\n")
	full := filepath.Join(root, "bin/blob.bin")
	_ = os.MkdirAll(filepath.Dir(full), 0o755)
	_ = os.WriteFile(full, body, 0o644)
	testfixture.Git(t, root, "add", "bin/blob.bin")

	entries, raw, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	set, err := WtSections(wtContext(), repo, DefaultDiffOpts, nil, entries)
	if err != nil {
		t.Fatalf("WtSections: %v", err)
	}
	if len(set.Staged) != 1 {
		t.Fatalf("staged = %+v, want the single blob addition", set.Staged)
	}
	fd := set.Staged[0]
	if !fd.Binary || !fd.NewFile || fd.Size != int64(len(body)) {
		t.Errorf("binary staged addition = %+v, want Binary with size %d", fd, len(body))
	}
	_ = raw
}

func TestWtStagedPatchModeOnly(t *testing.T) {
	repo, root := wtRepo(t)
	run := filepath.Join(root, "tools/run.sh")
	if err := os.Chmod(run, 0o755); err != nil {
		t.Fatal(err)
	}
	testfixture.Git(t, root, "add", "tools/run.sh")

	raw, err := WtStagedPatch(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WtStagedPatch: %v", err)
	}
	if !strings.Contains(string(raw), "old mode") || !strings.Contains(string(raw), "new mode") {
		t.Fatalf("mode-only patch = %q, want old/new mode lines", raw)
	}
	files := diff.ParseUnified(raw)
	if len(files) != 1 || files[0].Path != "tools/run.sh" || len(files[0].Hunks) != 0 {
		t.Fatalf("mode-only parsed as %+v, want one diff without hunks", files)
	}
}

func TestWtStagedPatchUnbornHead(t *testing.T) {
	root := testfixture.New(t, testfixture.Empty)
	repo, err := DiscoverRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "first.txt", "born\n")
	testfixture.Git(t, root, "add", "first.txt")

	raw, err := WtStagedPatch(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WtStagedPatch on an unborn HEAD: %v", err)
	}
	files := diff.ParseUnified(raw)
	if len(files) != 1 || !files[0].NewFile {
		t.Fatalf("unborn HEAD staged addition parsed as %+v", files)
	}
	entries, _, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatalf("WtStatus on an unborn HEAD: %v", err)
	}
	if len(entries) != 1 || entries[0].Cat != WtStaged || entries[0].Letter() != 'A' {
		t.Fatalf("unborn HEAD entries = %+v, want the staged addition", entries)
	}
}

func TestWtUnstagedPatchConflict(t *testing.T) {
	repo, root := wtRepo(t)
	mergeConflict(t, root)

	// The worktree side carries Git's combined conflict diff.
	raw, err := WtUnstagedPatch(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WtUnstagedPatch: %v", err)
	}
	files := diff.ParseUnified(raw)
	if len(files) != 1 || files[0].Path != "README.md" {
		t.Fatalf("conflict patch parsed as %+v, want the combined README.md diff", files)
	}
	h := files[0].Hunks[0]
	if len(h.Parents) != 2 {
		t.Fatalf("combined hunk parents = %d, want 2", len(h.Parents))
	}
	var sawMarked bool
	for _, l := range h.Lines {
		if len(l.Marks) == 2 {
			sawMarked = true
		}
	}
	if !sawMarked {
		t.Error("combined hunk lines carry no per-parent marks")
	}

	// The index side of an unmerged path has no usable patch.
	cached, err := WtStagedPatch(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WtStagedPatch: %v", err)
	}
	if cachedFiles := diff.ParseUnified(cached); len(cachedFiles) != 0 {
		t.Errorf("staged side of an unmerged path parsed as %+v, want nothing usable", cachedFiles)
	}
}

func TestWtUnstagedPatchWordDiff(t *testing.T) {
	repo, root := wtRepo(t)
	app := filepath.Join(root, "src/app.go")
	orig, err := os.ReadFile(app)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(app, bytes.Replace(orig, []byte("lane fixed"), []byte("lane fixed firmly"), 1), 0o644)

	opts := DefaultDiffOpts
	opts.WordDiff = true
	raw, err := WtUnstagedPatch(wtContext(), repo, opts, nil)
	if err != nil {
		t.Fatalf("WtUnstagedPatch word-diff: %v", err)
	}
	files := diff.ParseWordDiff(raw)
	if len(files) != 1 || files[0].Path != "src/app.go" {
		t.Fatalf("word-diff parsed as %+v", files)
	}
	var sawSeg bool
	for _, l := range files[0].Hunks[0].Lines {
		if l.HasWords() {
			sawSeg = true
		}
	}
	if !sawSeg {
		t.Error("word-diff produced no intraline segments")
	}
}

func TestWtSectionsPathspec(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"src edit\")\n}\n")
	writeFile(t, root, "tools/run.sh", "#!/bin/sh\nexec ./app --scoped\n")
	testfixture.Git(t, root, "add", "tools/run.sh")
	writeFile(t, root, "loose.txt", "root\n")

	entries, raw, err := WtStatus(wtContext(), repo, []string{"src"})
	if err != nil {
		t.Fatal(err)
	}
	set, err := WtSections(wtContext(), repo, DefaultDiffOpts, []string{"src"}, entries)
	if err != nil {
		t.Fatalf("WtSections: %v", err)
	}
	if len(set.Unstaged) != 1 || set.Unstaged[0].Path != "src/app.go" {
		t.Errorf("unstaged = %+v, want only src/app.go", set.Unstaged)
	}
	if len(set.Staged) != 0 {
		t.Errorf("staged = %+v, want none (run.sh is outside the pathspec)", set.Staged)
	}
	if len(set.Untracked) != 0 {
		t.Errorf("untracked = %+v, want none (loose.txt is outside the pathspec)", set.Untracked)
	}
	_ = raw
}

// ---------- snapshot ----------

func TestWorktreeSnapshot(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"snapshot staged\")\n}\n")
	testfixture.Git(t, root, "add", "src/app.go")
	writeFile(t, root, "src/app.go", "package main\n\nfunc main() {\n\tprintln(\"snapshot staged and more\")\n}\n")
	writeFile(t, root, "loose.txt", "untracked content\n")

	entries, set, fp, err := WorktreeSnapshot(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WorktreeSnapshot: %v", err)
	}
	if fp == "" {
		t.Error("empty fingerprint")
	}

	cats := map[WtCategory][]string{}
	for _, e := range entries {
		cats[e.Cat] = append(cats[e.Cat], e.Path)
	}
	if !contains(cats[WtStaged], "src/app.go") {
		t.Errorf("staged entries = %v, want src/app.go", cats[WtStaged])
	}
	if !contains(cats[WtUnstaged], "src/app.go") {
		t.Errorf("unstaged entries = %v, want src/app.go", cats[WtUnstaged])
	}
	if !contains(cats[WtUntracked], "loose.txt") {
		t.Errorf("untracked entries = %v, want loose.txt", cats[WtUntracked])
	}
	if len(set.Staged) != 1 || set.Staged[0].Path != "src/app.go" {
		t.Errorf("staged section = %+v, want the app.go diff", set.Staged)
	}
	if len(set.Unstaged) != 1 || set.Unstaged[0].Path != "src/app.go" {
		t.Errorf("unstaged section = %+v, want the app.go diff", set.Unstaged)
	}
	if len(set.Untracked) != 1 || !set.Untracked[0].NewFile {
		t.Errorf("untracked section = %+v, want the loose.txt addition", set.Untracked)
	}

	// The landed fingerprint matches a fresh poll of the same state.
	if _, freshFP, err := WorktreePoll(wtContext(), repo, nil); err != nil {
		t.Fatal(err)
	} else if freshFP != fp {
		t.Errorf("snapshot fp %s != poll fp %s", fp, freshFP)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestWorktreeSnapshotRetriesMidRead drives the retry path with a
// scripted status source: the first attempt sees the state change
// between its two status reads and must re-read everything; the second
// attempt lands consistently.
func TestWorktreeSnapshotRetriesMidRead(t *testing.T) {
	repo, root := wtRepo(t)
	writeFile(t, root, "loose.txt", "untracked\n")

	realEntries, realRaw, err := WtStatus(wtContext(), repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(realEntries) == 0 {
		t.Fatal("expected a dirty fixture for the retry test")
	}

	calls := 0
	orig := wtStatus
	t.Cleanup(func() { wtStatus = orig })
	wtStatus = func(ctx context.Context, r *Repo, paths []string) ([]WtEntry, []byte, error) {
		calls++
		raw := realRaw
		if calls == 2 {
			// The second read of the first attempt disagrees with the
			// first: a mid-read change.
			raw = append(append([]byte{}, realRaw...), 0x20)
		}
		return realEntries, raw, nil
	}

	entries, set, fp, err := WorktreeSnapshot(wtContext(), repo, DefaultDiffOpts, nil)
	if err != nil {
		t.Fatalf("WorktreeSnapshot: %v", err)
	}
	if calls != 4 {
		t.Fatalf("status reads = %d, want 4 (two attempts of two reads)", calls)
	}
	if len(entries) != len(realEntries) {
		t.Fatalf("entries = %d, want the final status's %d", len(entries), len(realEntries))
	}
	if len(set.Untracked) != 1 {
		t.Errorf("untracked section = %+v, want loose.txt", set.Untracked)
	}
	wantFP, err := WtFingerprint(wtContext(), repo, realRaw, realEntries)
	if err != nil {
		t.Fatal(err)
	}
	if fp != wantFP {
		t.Errorf("fp = %s, want the fingerprint of the final status %s", fp, wantFP)
	}
}

// ---------- object sizes ----------

func TestBlobSizes(t *testing.T) {
	repo, root := wtRepo(t)
	app := filepath.Join(root, "src/app.go")
	data, err := os.ReadFile(app)
	if err != nil {
		t.Fatal(err)
	}
	ls := testfixture.Git(t, root, "ls-files", "-s", "src/app.go")
	fields := strings.Fields(ls)
	if len(fields) != 4 {
		t.Fatalf("ls-files: %q", ls)
	}
	sha := fields[1]

	headSHA := strings.TrimSpace(testfixture.Git(t, root, "rev-parse", "HEAD"))

	sizes, err := BlobSizes(wtContext(), repo, []string{sha, zeroSHA1, headSHA})
	if err != nil {
		t.Fatalf("BlobSizes: %v", err)
	}
	if sizes[sha] != int64(len(data)) {
		t.Errorf("blob size = %d, want %d", sizes[sha], len(data))
	}
	if sizes[zeroSHA1] != -1 {
		t.Errorf("missing object size = %d, want -1", sizes[zeroSHA1])
	}
	if sizes[headSHA] != -1 {
		t.Errorf("commit object size = %d, want -1 (not a blob)", sizes[headSHA])
	}
}

func TestReadCapped(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "cap")
	body := []byte("0123456789")
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		cap       int64
		wantLen   int
		wantTrunc bool
	}{
		{4, 4, true},    // cut inside the file
		{10, 10, false}, // exact fit at the cap
		{11, 10, false}, // cap beyond the file
		{0, 0, true},    // zero cap, non-empty file
	}
	for _, tt := range tests {
		f, err := os.Open(tmp)
		if err != nil {
			t.Fatal(err)
		}
		data, trunc := readCapped(f, tt.cap)
		_ = f.Close()
		if len(data) != tt.wantLen || trunc != tt.wantTrunc {
			t.Errorf("cap %d: got len=%d trunc=%v, want %d/%v",
				tt.cap, len(data), trunc, tt.wantLen, tt.wantTrunc)
		}
	}
}
