// worktree.go reads the current worktree state — staged, unstaged,
// untracked, and unmerged changes — as categorized entries plus their
// diffs, for the synthetic "Uncommitted changes" history row. Every read
// is read-only: status, cached/worktree diffs, batch object sizes, and
// bounded non-following file reads. Nothing here mutates the index or
// worktree, writes objects, or invokes external diff/textconv helpers.
package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/smhanov/squint/internal/diff"
)

// WtCategory classifies one kind of worktree change. The constants are in
// display order: staged, unstaged, untracked, unmerged.
type WtCategory int

const (
	// WtStaged is the change from HEAD to the index.
	WtStaged WtCategory = iota
	// WtUnstaged is the change from the index to the worktree.
	WtUnstaged
	// WtUntracked is a file absent from the index and not ignored.
	WtUntracked
	// WtUnmerged is an unresolved merge path.
	WtUnmerged
)

// String is the user-facing category label.
func (c WtCategory) String() string {
	switch c {
	case WtStaged:
		return "staged"
	case WtUnstaged:
		return "unstaged"
	case WtUntracked:
		return "untracked"
	default:
		return "unmerged"
	}
}

// Marker is the one-character category tag shown on file rows
// (S/W/?/U).
func (c WtCategory) Marker() string {
	switch c {
	case WtStaged:
		return "S"
	case WtUnstaged:
		return "W"
	case WtUntracked:
		return "?"
	default:
		return "U"
	}
}

// WtEntry is one path's change as reported by `git status
// --porcelain=v2`, categorized by the side that changed. A path with a
// staged and an unstaged change yields two entries, one per category.
// Paths are raw (core.quotePath=false and -z), so they may contain
// spaces, tabs, newlines, and quotes; they are never whitespace-split.
type WtEntry struct {
	// Cat is the change category.
	Cat WtCategory
	// XY is the raw two-letter status of the originating record.
	XY string
	// Sub is the four-character submodule state field ("N..." for
	// ordinary files, "S<m><u><o>" for submodules).
	Sub string
	// Path is the file's current path.
	Path string
	// Orig is the rename source; empty when not a rename.
	Orig string
	// IndexSHA is the index blob (hI); all zeros when the index has no
	// entry for the path.
	IndexSHA string
	// HeadSHA is the HEAD blob (hH); all zeros when HEAD has no entry.
	HeadSHA string
}

// Letter is the name-status letter for this entry's category: the staged
// (X) side for staged entries, the worktree (Y) side for unstaged ones,
// U for unmerged, A for untracked.
func (e WtEntry) Letter() byte {
	switch e.Cat {
	case WtStaged:
		return e.XY[0]
	case WtUnstaged:
		return e.XY[1]
	case WtUnmerged:
		return 'U'
	default:
		return 'A'
	}
}

// WtStatus reads the pathspec-scoped worktree status with
// `git status --porcelain=v2 -z --untracked-files=all --branch` and
// returns the parsed entries plus the raw output, which feeds the change
// fingerprint. Pathspecs are passed after `--` so Git applies its own
// pathspec semantics (including magic pathspecs) to every category.
func WtStatus(ctx context.Context, repo *Repo, paths []string) ([]WtEntry, []byte, error) {
	args := []string{"status", "--porcelain=v2", "-z", "--untracked-files=all", "--branch"}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	out, err := NewRunner(repo.Root).Run(ctx, args...)
	if err != nil {
		return nil, nil, err
	}
	return parseWtStatus(out), out, nil
}

// parseWtStatus parses NUL-terminated porcelain v2 records. Header
// records ("# branch.*" and "h ..." lines) are skipped; "1" and "2"
// records carry the XY status and five object IDs, "u" records carry the
// unmerged triple, "?" records carry the path alone, and "2" (rename)
// records are followed by the original path as its own NUL record.
func parseWtStatus(raw []byte) []WtEntry {
	records := strings.Split(string(raw), "\x00")
	var entries []WtEntry
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if rec == "" || rec[0] == '#' || rec[0] == 'h' {
			continue // headers: nothing the entry list needs
		}
		switch rec[0] {
		case '?':
			entries = append(entries, WtEntry{Cat: WtUntracked, Path: rec[2:]})
		case '1':
			e, ok := parseWtTracked(rec)
			if !ok {
				continue
			}
			if e.XY[0] != '.' {
				entries = append(entries, WtEntry{Cat: WtStaged, XY: e.XY, Sub: e.Sub, Path: e.Path, IndexSHA: e.IndexSHA, HeadSHA: e.HeadSHA})
			}
			if e.XY[1] != '.' {
				entries = append(entries, WtEntry{Cat: WtUnstaged, XY: e.XY, Sub: e.Sub, Path: e.Path, IndexSHA: e.IndexSHA, HeadSHA: e.HeadSHA})
			}
		case '2':
			e, ok := parseWtTracked(rec)
			if !ok {
				continue
			}
			// The rename source is the next NUL record, per the v2
			// format; a raw path cannot be mistaken for a record.
			if i+1 >= len(records) {
				continue
			}
			e.Orig = records[i+1]
			i++
			if e.XY[0] != '.' {
				entries = append(entries, WtEntry{Cat: WtStaged, XY: e.XY, Sub: e.Sub, Path: e.Path, Orig: e.Orig, IndexSHA: e.IndexSHA, HeadSHA: e.HeadSHA})
			}
			if e.XY[1] != '.' {
				entries = append(entries, WtEntry{Cat: WtUnstaged, XY: e.XY, Sub: e.Sub, Path: e.Path, Orig: e.Orig, IndexSHA: e.IndexSHA, HeadSHA: e.HeadSHA})
			}
		case 'u':
			if e, ok := parseWtUnmerged(rec); ok {
				entries = append(entries, e)
			}
		}
		// '!' (ignored) records appear only with --ignored, which
		// squint never passes; any other leading byte is ignored.
	}
	return entries
}

// parseWtTracked parses a "1"/"2" record's fixed fields: XY, the
// submodule state, mH mI mW (modes), hH hI (object IDs), and whatever
// follows (the path for "1", "<similarity> <path>" for "2"). The split
// points are exact: every field before the trailing part is space-free,
// so the path — which may contain spaces — is the remainder, never
// field-split.
func parseWtTracked(rec string) (WtEntry, bool) {
	if len(rec) < 15 {
		return WtEntry{}, false
	}
	e := WtEntry{XY: rec[2:4], Sub: rec[5:9]}
	// Fields after the prefix: mH mI mW hH hI <trailing>.
	fields := strings.SplitN(rec[10:], " ", 5)
	if len(fields) != 5 {
		return WtEntry{}, false
	}
	hI, rest, ok := strings.Cut(fields[4], " ")
	if !ok {
		return WtEntry{}, false
	}
	e.IndexSHA, e.HeadSHA = hI, fields[3]
	if rec[0] == '2' {
		// Trailing is "<R or C><score> <path>".
		sp, path, ok2 := strings.Cut(rest, " ")
		if !ok2 || sp == "" {
			return WtEntry{}, false
		}
		e.Path = path
		return e, true
	}
	e.Path = rest
	return e, true
}

// parseWtUnmerged parses a "u" record: the XY status, the submodule
// state, m1 m2 m3 mW h1 h2 h3, and the path. Stage 1 is the HEAD side,
// stage 3 the worktree side; the entry's SHA fields carry those two.
func parseWtUnmerged(rec string) (WtEntry, bool) {
	if len(rec) < 15 {
		return WtEntry{}, false
	}
	// Fields after the prefix: m1 m2 m3 mW h1 h2 h3 <path>.
	fields := strings.SplitN(rec[10:], " ", 8)
	if len(fields) != 8 {
		return WtEntry{}, false
	}
	return WtEntry{
		Cat:      WtUnmerged,
		XY:       rec[2:4],
		Sub:      rec[5:9],
		IndexSHA: fields[6], // h3: worktree side
		HeadSHA:  fields[4], // h1: HEAD side
		Path:     fields[7],
	}, true
}

// WtStagedPatch returns the HEAD→index patch. On an unborn HEAD git
// diffs against the empty tree without any empty-tree object being
// created or passed.
func WtStagedPatch(ctx context.Context, repo *Repo, opts DiffOpts, paths []string) ([]byte, error) {
	args := []string{"diff", "--cached", "--patch", "--no-ext-diff", "--no-textconv", "--color=never", "-M"}
	args = append(args, diffOptArgs(opts)...)
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	return NewRunner(repo.Root).Run(ctx, args...)
}

// WtUnstagedPatch returns the index→worktree patch. Unmerged paths come
// back as combined ("diff --cc") sections: Git's available worktree
// conflict diff, rendered with the conflict markers in place.
func WtUnstagedPatch(ctx context.Context, repo *Repo, opts DiffOpts, paths []string) ([]byte, error) {
	args := []string{"diff", "--patch", "--no-ext-diff", "--no-textconv", "--color=never", "-M"}
	args = append(args, diffOptArgs(opts)...)
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	return NewRunner(repo.Root).Run(ctx, args...)
}

// WtSectionSet is the diff content of one worktree state: the staged and
// unstaged patches parsed into per-file diffs (the unstaged list carries
// the combined sections of unmerged paths) plus the untracked additions
// rendered from bounded safe reads.
type WtSectionSet struct {
	Staged    []diff.FileDiff
	Unstaged  []diff.FileDiff
	Untracked []diff.FileDiff
}

// WtSections reads and parses the diff content for the given status
// entries under the viewer options. Patches are requested only for
// categories the status actually reports; pathspecs apply to every
// category through Git.
func WtSections(ctx context.Context, repo *Repo, opts DiffOpts, paths []string, entries []WtEntry) (WtSectionSet, error) {
	var res WtSectionSet
	parse := diff.ParseUnified
	if opts.WordDiff {
		parse = diff.ParseWordDiff
	}
	if anyCat(entries, WtStaged) {
		raw, err := WtStagedPatch(ctx, repo, opts, paths)
		if err != nil {
			return res, err
		}
		res.Staged = parse(raw)
		enrichStagedSizes(ctx, repo, entries, res.Staged)
	}
	if anyCat(entries, WtUnstaged) || anyCat(entries, WtUnmerged) {
		raw, err := WtUnstagedPatch(ctx, repo, opts, paths)
		if err != nil {
			return res, err
		}
		res.Unstaged = parse(raw)
		enrichUnstagedSizes(repo, entries, res.Unstaged)
	}
	if anyCat(entries, WtUntracked) {
		res.Untracked = WtUntrackedFiles(ctx, repo, entries, opts.WordDiff)
	}
	return res, nil
}

func anyCat(entries []WtEntry, cat WtCategory) bool {
	for i := range entries {
		if entries[i].Cat == cat {
			return true
		}
	}
	return false
}

// shaIsSet reports whether an object ID field holds a real hash (the
// absence markers are all-zero strings).
func shaIsSet(s string) bool {
	return strings.Trim(s, "0") != ""
}

// enrichStagedSizes fills [binary · size] for staged binary entries from
// one batched cat-file lookup of the index/HEAD blobs the status
// reported; a lookup failure only loses the size, not the marker.
func enrichStagedSizes(ctx context.Context, repo *Repo, entries []WtEntry, diffs []diff.FileDiff) {
	type key struct{ path, orig string }
	binaries := make(map[key]*diff.FileDiff)
	for i := range diffs {
		if diffs[i].Binary && diffs[i].Size == 0 {
			binaries[key{diffs[i].Path, diffs[i].OldPath}] = &diffs[i]
		}
	}
	if len(binaries) == 0 {
		return
	}
	seen := make(map[string]bool)
	var shas []string
	for i := range entries {
		e := &entries[i]
		if e.Cat != WtStaged {
			continue
		}
		if binaries[key{e.Path, e.Orig}] == nil {
			continue
		}
		for _, sha := range []string{e.IndexSHA, e.HeadSHA} {
			if shaIsSet(sha) && !seen[sha] {
				seen[sha] = true
				shas = append(shas, sha)
			}
		}
	}
	if len(shas) == 0 {
		return
	}
	sizes, err := BlobSizes(ctx, repo, shas)
	if err != nil {
		return
	}
	for i := range entries {
		e := &entries[i]
		if e.Cat != WtStaged {
			continue
		}
		b := binaries[key{e.Path, e.Orig}]
		if b == nil || b.Size > 0 {
			continue
		}
		for _, sha := range []string{e.IndexSHA, e.HeadSHA} {
			if sz, ok := sizes[sha]; ok && sz >= 0 {
				b.Size = sz
				break
			}
		}
	}
}

// enrichUnstagedSizes fills [binary · size] for unstaged binary entries
// from the worktree file's size; a vanished or unreadable file keeps the
// bare [binary] marker.
func enrichUnstagedSizes(repo *Repo, entries []WtEntry, diffs []diff.FileDiff) {
	type key struct{ path, orig string }
	binaries := make(map[key]*diff.FileDiff)
	for i := range diffs {
		if diffs[i].Binary && diffs[i].Size == 0 {
			binaries[key{diffs[i].Path, diffs[i].OldPath}] = &diffs[i]
		}
	}
	for i := range entries {
		e := &entries[i]
		if e.Cat != WtUnstaged || binaries[key{e.Path, e.Orig}] == nil {
			continue
		}
		if st, err := os.Lstat(filepath.Join(repo.Root, filepath.FromSlash(e.Path))); err == nil {
			binaries[key{e.Path, e.Orig}].Size = st.Size()
		}
	}
}

// BlobSizes looks up the sizes of the named objects in one batched
// `git cat-file --batch-check` call (IDs on stdin, no per-object
// process). Objects that are missing or not blobs map to -1.
func BlobSizes(ctx context.Context, repo *Repo, shas []string) (map[string]int64, error) {
	in := make([]byte, 0, len(shas)*40)
	for _, s := range shas {
		in = append(in, s...)
		in = append(in, '\n')
	}
	out, err := NewRunner(repo.Root).RunStdin(ctx, in,
		"cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64, len(shas))
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		// A missing object is reported as "<sha> missing", two fields.
		if len(fields) == 2 {
			sizes[fields[0]] = -1
			continue
		}
		if len(fields) != 3 {
			continue
		}
		if fields[1] != "blob" {
			sizes[fields[0]] = -1
			continue
		}
		n, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			sizes[fields[0]] = -1
			continue
		}
		sizes[fields[0]] = n
	}
	return sizes, nil
}

// Untracked rendering bounds: per-file read cap, total content budget,
// and the NUL-sniff window for the binary decision.
const (
	untrackedFileCap     = 1 << 20 // per file
	untrackedTotalCap    = 3 << 20 // across all untracked files
	untrackedBinarySniff = 8000    // a NUL in this prefix marks binary
)

// WtUntrackedFiles renders the untracked entries as addition diffs
// built in Go from bounded, non-following reads: regular text files get
// a git-format patch (so they parse and highlight exactly like a
// git-generated one), binary files are flagged with their size,
// symlinks show their target without the target being read, and files
// that vanished or cannot be safely read get an explicit placeholder
// note instead of content. Entries render in raw-path order.
func WtUntrackedFiles(ctx context.Context, repo *Repo, entries []WtEntry, wordDiff bool) []diff.FileDiff {
	var untracked []WtEntry
	for i := range entries {
		if entries[i].Cat == WtUntracked {
			untracked = append(untracked, entries[i])
		}
	}
	sort.Slice(untracked, func(i, j int) bool { return untracked[i].Path < untracked[j].Path })

	out := make([]diff.FileDiff, 0, len(untracked))
	var budget int64 = untrackedTotalCap
	for i := range untracked {
		if err := ctx.Err(); err != nil {
			out = append(out, diff.FileDiff{Path: untracked[i].Path, Note: "read interrupted"})
			continue
		}
		out = append(out, readUntrackedFile(repo, &untracked[i], wordDiff, &budget))
	}
	return out
}

// readUntrackedFile renders one untracked path. Lstat never follows a
// symlink; regular files are opened without following and re-checked
// through the descriptor so a replacement race degrades to a
// placeholder instead of a read of the wrong thing.
func readUntrackedFile(repo *Repo, e *WtEntry, wordDiff bool, budget *int64) diff.FileDiff {
	full := filepath.Join(repo.Root, filepath.FromSlash(e.Path))
	st, err := os.Lstat(full)
	if err != nil {
		return diff.FileDiff{Path: e.Path, Note: "file vanished before it could be read"}
	}
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		tgt, err := os.Readlink(full)
		if err != nil {
			return diff.FileDiff{Path: e.Path, Note: "symlink target unreadable"}
		}
		return diff.FileDiff{Path: e.Path, Note: "link → " + tgt}
	case st.Mode().IsRegular():
		if *budget <= 0 {
			return diff.FileDiff{Path: e.Path, Note: "content not read (size budget)"}
		}
		f, err := openNoFollow(full)
		if err != nil {
			return diff.FileDiff{Path: e.Path, Note: "unreadable file"}
		}
		defer f.Close() //nolint:errcheck // best-effort close
		fst, err := f.Stat()
		if err != nil || !fst.Mode().IsRegular() {
			return diff.FileDiff{Path: e.Path, Note: "file changed type before it could be read"}
		}
		cap := min64(untrackedFileCap, *budget)
		data, truncated := readCapped(f, cap)
		*budget -= int64(len(data))
		if isBinary(data) {
			return diff.FileDiff{Path: e.Path, Binary: true, Size: fst.Size()}
		}
		return synthesizeAddition(e.Path, data, truncated, wordDiff)
	default:
		// fifo, socket, device, …: never read
		return diff.FileDiff{Path: e.Path, Note: "special file — not read (" + modeName(st) + ")"}
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// modeName names the special file type for a placeholder note.
func modeName(st os.FileInfo) string {
	switch st.Mode() & os.ModeType {
	case os.ModeNamedPipe:
		return "fifo"
	case os.ModeSocket:
		return "socket"
	case os.ModeDevice:
		return "device"
	case os.ModeCharDevice:
		return "char device"
	default:
		return "special"
	}
}

// readCapped reads at most cap bytes from f, reporting whether the file
// continued past the cap (or a read failed short of it).
func readCapped(f *os.File, cap int64) ([]byte, bool) {
	data := make([]byte, 0, min64(cap, 64*1024))
	buf := make([]byte, 32*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			room := cap - int64(len(data))
			if int64(n) > room {
				// The read overran the cap: the file held more than the
				// cap allows, so the result is cut.
				return append(data, buf[:room]...), true
			}
			data = append(data, buf[:n]...)
			if int64(len(data)) == cap {
				// Landed exactly on the cap; one byte decides a cut from
				// an exact fit.
				var extra [1]byte
				m, _ := f.Read(extra[:])
				return data, m == 1
			}
			if err != nil {
				return data, true // read failed short of the cap
			}
			continue
		}
		if err != nil {
			return data, false // EOF: nothing beyond what was kept
		}
	}
}

// isBinary applies the same test Git applies for its "Binary files …
// differ" decision as far as a read-only viewer can: a NUL byte in the
// sniffed prefix.
func isBinary(data []byte) bool {
	n := len(data)
	if n > untrackedBinarySniff {
		n = untrackedBinarySniff
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// quoteForHeader C-quotes a path exactly the way git does in diff
// headers under core.quotePath=false: paths with control bytes (DEL
// included), double quotes, or backslashes are quoted; unicode and
// spaces stay raw. The reader (diff.headerPath/unquote) round-trips
// strconv.Quote, so the synthesized header parses back to the exact
// raw path.
func quoteForHeader(p string) string {
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			return strconv.Quote(p)
		}
	}
	return p
}

// headerSide is the path form of a "--- "/ "+++ " line: the quoted form
// above, or the raw path with git's trailing tab — appended when the
// raw path holds a space or a high-bit byte — so the path's end stays
// unambiguous to any reader that splits on the tab.
func headerSide(p string) string {
	if q := quoteForHeader(p); q != p {
		return q
	}
	for i := 0; i < len(p); i++ {
		if p[i] == ' ' || p[i] >= 0x80 {
			return p + "\t"
		}
	}
	return p
}

// synthesizeAddition builds a git-format unified patch for a new file
// and parses it through the same parser git output goes through, so an
// untracked file renders identically to a staged addition of the same
// content. wordDiff mirrors git --word-diff=plain for pure additions
// (brace-wrapped lines; empty lines stay bare).
func synthesizeAddition(path string, data []byte, truncated bool, wordDiff bool) diff.FileDiff {
	content := string(data)
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1] // artifact of the trailing newline
	}
	var b strings.Builder
	b.WriteString("diff --git a/")
	b.WriteString(quoteForHeader(path))
	b.WriteString(" b/")
	b.WriteString(quoteForHeader(path))
	b.WriteString("\nnew file mode 100644\n--- /dev/null\n")
	b.WriteString("+++ ")
	b.WriteString(headerSide(path))
	b.WriteString("\n")
	if len(lines) > 0 {
		fmt.Fprintf(&b, "@@ -0,0 +%d @@\n", len(lines))
		noFinalNL := !strings.HasSuffix(content, "\n")
		for i, line := range lines {
			if wordDiff {
				if line == "" {
					b.WriteString("\n") // git prints an empty line bare
				} else {
					b.WriteString("{+")
					b.WriteString(line)
					b.WriteString("+}\n")
				}
			} else {
				b.WriteString("+")
				b.WriteString(line)
				b.WriteString("\n")
			}
			if noFinalNL && i == len(lines)-1 {
				b.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	parse := diff.ParseUnified
	if wordDiff {
		parse = diff.ParseWordDiff
	}
	parsed := parse([]byte(b.String()))
	if len(parsed) == 0 {
		fd := diff.FileDiff{Path: path, NewFile: true}
		if len(lines) == 0 {
			fd.Note = "(empty file)"
		}
		return fd
	}
	fd := parsed[0]
	fd.Path = path
	if len(lines) == 0 {
		fd.Note = "(empty file)"
	}
	if truncated {
		if fd.Note != "" {
			fd.Note += " · "
		}
		fd.Note += "[content truncated]"
	}
	return fd
}

// Fingerprint bounds: per-file content read and total content read.
// Exhausting the budget stops further hashing deterministically (paths
// are hashed in sorted order), keeping fingerprints comparable across
// polls.
const (
	fingerprintFileCap  = 4 << 20
	fingerprintTotalCap = 32 << 20
)

// WtFingerprint fingerprints the worktree state the view would render:
// the raw status output (structure, staged hashes, branch headers) plus
// the worktree content of paths whose worktree side is dirty and the
// stat of untracked paths. An in-place edit of an already-dirty file
// — same size, even with a restored mtime — changes its content hash
// and therefore the fingerprint; a same-content re-`add` changes the
// status hashes. Untracked content is stat-based (size, mtime, ctime):
// cheap per poll, and a content hash of every untracked file per two
// seconds would dominate the poll cost on large trees.
func WtFingerprint(ctx context.Context, repo *Repo, raw []byte, entries []WtEntry) (string, error) {
	h := sha256.New()
	h.Write(raw)
	h.Write([]byte{0})

	kind := map[string]byte{}
	for i := range entries {
		switch entries[i].Cat {
		case WtUntracked:
			kind[entries[i].Path] = 'u'
		case WtUnstaged, WtUnmerged:
			// The worktree side is dirty: its content matters. Staged-
			// only paths need no content hash — the status hashes
			// already move when the staged blob moves.
			if _, ok := kind[entries[i].Path]; !ok {
				kind[entries[i].Path] = 't'
			}
		}
	}
	paths := make([]string, 0, len(kind))
	for p := range kind {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var budget int64 = fingerprintTotalCap
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		full := filepath.Join(repo.Root, filepath.FromSlash(p))
		switch kind[p] {
		case 'u':
			st, err := os.Lstat(full)
			if err != nil {
				hashPathRecord(h, 'u', p, -1, nil)
				continue
			}
			var rec [24]byte
			binary.BigEndian.PutUint64(rec[0:8], uint64(st.Size()))
			binary.BigEndian.PutUint64(rec[8:16], uint64(st.ModTime().UnixNano()))
			binary.BigEndian.PutUint64(rec[16:24], uint64(fileCtime(st)))
			hashPathRecord(h, 'u', p, -1, rec[:])
		default:
			f, err := os.Open(full)
			if err != nil {
				hashPathRecord(h, 't', p, -1, nil)
				continue
			}
			var size int64 = -1
			if st, err := f.Stat(); err == nil {
				size = st.Size()
			}
			rem := min64(fingerprintFileCap, budget)
			var content []byte
			if rem > 0 {
				content, _ = readCapped(f, rem)
				budget -= int64(len(content))
			}
			_ = f.Close()
			hashPathRecord(h, 't', p, size, content)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// hashPathRecord frames one path's contribution: kind, size, path,
// content. The framing keeps contributions unambiguous across paths.
func hashPathRecord(h io.Writer, k byte, path string, size int64, content []byte) {
	var head [9]byte
	head[0] = k
	binary.BigEndian.PutUint64(head[1:9], uint64(size))
	_, _ = h.Write(head[:9])
	_, _ = h.Write([]byte(path))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(content)
}

// WorktreePoll is the lightweight periodic check: one status read and
// one fingerprint, no diffs. A changed fingerprint is the trigger for a
// full WorktreeSnapshot.
func WorktreePoll(ctx context.Context, repo *Repo, paths []string) ([]WtEntry, string, error) {
	entries, raw, err := WtStatus(ctx, repo, paths)
	if err != nil {
		return nil, "", err
	}
	fp, err := WtFingerprint(ctx, repo, raw, entries)
	if err != nil {
		return nil, "", err
	}
	return entries, fp, nil
}

// WorktreeSnapshot is one full read of the worktree view: the status
// entries, the categorized diff sections under opts, and a change
// fingerprint. The status is read before and after the diff reads; when
// the worktree changed in between the whole read is retried once, so a
// landed snapshot is internally consistent unless the worktree churns
// twice in a row. The returned fingerprint is computed from the final
// status read.
// wtStatus is the status reader WorktreeSnapshot uses; tests substitute
// a scripted sequence to exercise the mid-read retry deterministically.
var wtStatus = WtStatus

func WorktreeSnapshot(ctx context.Context, repo *Repo, opts DiffOpts, paths []string) ([]WtEntry, WtSectionSet, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		entries, raw, err := wtStatus(ctx, repo, paths)
		if err != nil {
			return nil, WtSectionSet{}, "", err
		}
		sections, err := WtSections(ctx, repo, opts, paths, entries)
		if err != nil {
			return nil, WtSectionSet{}, "", err
		}
		entries2, raw2, err := wtStatus(ctx, repo, paths)
		if err != nil {
			return nil, WtSectionSet{}, "", err
		}
		if bytes.Equal(raw, raw2) || attempt == 1 {
			// On the final attempt the worktree churned twice in a row:
			// land the freshest read; the next poll re-checks.
			fp, err := WtFingerprint(ctx, repo, raw2, entries2)
			if err != nil {
				return nil, WtSectionSet{}, "", err
			}
			return entries2, sections, fp, nil
		}
		// The worktree changed mid-read: retry once with fresh data.
	}
	// Unreachable: the loop returns on its final attempt.
	return nil, WtSectionSet{}, "", fmt.Errorf("worktree changed while reading")
}
