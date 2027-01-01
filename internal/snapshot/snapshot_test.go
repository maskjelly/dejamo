package snapshot

import (
	"bytes"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
	"github.com/maskjelly/dejamo/internal/glob"
)

// isolateGit keeps the developer's git configuration out of the tests.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// git tidies a repository in the background after a fetch or a push,
	// which would still be writing when the test's directory is removed.
	t.Setenv("GIT_CONFIG_COUNT", "3")
	t.Setenv("GIT_CONFIG_KEY_0", "gc.auto")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	t.Setenv("GIT_CONFIG_KEY_1", "maintenance.auto")
	t.Setenv("GIT_CONFIG_VALUE_1", "false")
	t.Setenv("GIT_CONFIG_KEY_2", "receive.autogc")
	t.Setenv("GIT_CONFIG_VALUE_2", "false")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates an empty repository. Its path has symlinks resolved, as
// gitx.Root would return it.
func newRepo(t *testing.T, initArgs ...string) string {
	t.Helper()
	isolateGit(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, root, append([]string{"init", "-q"}, initArgs...)...)
	return root
}

func put(t *testing.T, root, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, root, target, rel string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func baseDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "base")
}

func freeze(t *testing.T, root string, skip func(string) bool) *Snapshot {
	t.Helper()
	s, err := FromWorktree(root, baseDir(t), skip)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func hashObject(t *testing.T, root, rel string) string {
	t.Helper()
	return git(t, root, "hash-object", "--", rel)
}

func TestFromWorktreeSelection(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitignore", []byte("*.log\nbuild/\n"), 0o644)
	put(t, root, "committed.txt", []byte("committed\n"), 0o644)
	put(t, root, "modified.txt", []byte("v1\n"), 0o644)
	put(t, root, "deleted.txt", []byte("gone soon\n"), 0o644)
	put(t, root, "skipme/secret.txt", []byte("s\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "init")

	put(t, root, "modified.txt", []byte("v2 not staged\n"), 0o644)
	put(t, root, "staged.txt", []byte("staged only\n"), 0o644)
	git(t, root, "add", "staged.txt")
	put(t, root, "untracked.txt", []byte("untracked\n"), 0o644)
	put(t, root, "debug.log", []byte("ignored\n"), 0o644)
	put(t, root, "build/out.bin", []byte("ignored\n"), 0o644)
	if err := os.Remove(filepath.Join(root, "deleted.txt")); err != nil {
		t.Fatal(err)
	}

	s := freeze(t, root, func(p string) bool { return strings.HasPrefix(p, "skipme/") })
	want := []string{".gitignore", "committed.txt", "modified.txt", "staged.txt", "untracked.txt"}
	if got := s.Paths(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %q, want %q", got, want)
	}
	if s.Len() != len(want) {
		t.Errorf("Len = %d", s.Len())
	}
	for _, p := range s.Paths() {
		if strings.HasPrefix(p, ".git/") {
			t.Errorf(".git content in snapshot: %s", p)
		}
		e, _ := s.Get(p)
		if want := hashObject(t, root, p); e.ID != want {
			t.Errorf("%s: id %s, want %s", p, e.ID, want)
		}
	}
	e, _ := s.Get("modified.txt")
	if e.ID != gitx.BlobID("sha1", []byte("v2 not staged\n")) {
		t.Errorf("modified.txt has the id of the old content")
	}
	if _, ok := s.Get("deleted.txt"); ok {
		t.Error("deleted file in snapshot")
	}
	if s.Format != "sha1" || s.Source != "work tree" || s.Dir == "" {
		t.Errorf("Format=%q Source=%q Dir=%q", s.Format, s.Source, s.Dir)
	}
	for _, p := range []string{".git", "debug.log", "build", "skipme/secret.txt", "deleted.txt"} {
		if _, err := os.Lstat(filepath.Join(s.Dir, p)); err == nil {
			t.Errorf("%s exists in base directory", p)
		}
	}
}

func TestFromWorktreeIDsAndModes(t *testing.T) {
	root := newRepo(t)
	big := make([]byte, 5<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	put(t, root, "empty", nil, 0o644)
	put(t, root, "small.txt", []byte("small\n"), 0o644)
	put(t, root, "big.bin", big, 0o644)
	put(t, root, "nul.bin", []byte("a\x00b\x00\xff\xfe\x00"), 0o644)
	put(t, root, "run.sh", []byte("#!/bin/sh\necho hi\n"), 0o755)
	put(t, root, "crlf.txt", []byte("a\r\nb\r\n"), 0o644)
	symlink(t, root, "small.txt", "link")
	symlink(t, root, "../outside/target with space", "dir/link2")
	put(t, root, "dir/keep", []byte("k"), 0o644)

	s := freeze(t, root, nil)
	if s.Len() != 9 {
		t.Fatalf("paths = %q", s.Paths())
	}
	for _, p := range []string{"empty", "small.txt", "big.bin", "nul.bin", "run.sh", "crlf.txt", "dir/keep"} {
		e, ok := s.Get(p)
		if !ok {
			t.Fatalf("%s missing", p)
		}
		if want := hashObject(t, root, p); e.ID != want {
			t.Errorf("%s: id %s, want %s", p, e.ID, want)
		}
		wantMode := uint32(gitx.ModeFile)
		if p == "run.sh" {
			wantMode = gitx.ModeExec
		}
		if e.Mode != wantMode {
			t.Errorf("%s: mode %o, want %o", p, e.Mode, wantMode)
		}
	}
	if e, _ := s.Get("run.sh"); e.ModeString() != "100755" {
		t.Errorf("ModeString = %s", e.ModeString())
	}

	tmp := t.TempDir()
	for rel, target := range map[string]string{"link": "small.txt", "dir/link2": "../outside/target with space"} {
		e, _ := s.Get(rel)
		if e.Mode != gitx.ModeSymlink {
			t.Errorf("%s: mode %o, want 120000", rel, e.Mode)
		}
		tf := filepath.Join(tmp, "t")
		if err := os.WriteFile(tf, []byte(target), 0o644); err != nil {
			t.Fatal(err)
		}
		if want := git(t, root, "hash-object", tf); e.ID != want {
			t.Errorf("%s: id %s, want %s", rel, e.ID, want)
		}
		fi, err := os.Lstat(filepath.Join(s.Dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: base holds %v, not a symlink", rel, fi.Mode())
		}
		if got, _ := os.Readlink(filepath.Join(s.Dir, rel)); got != target {
			t.Errorf("%s: base link -> %q, want %q", rel, got, target)
		}
	}

	// git add agrees with every mode and id.
	git(t, root, "add", "-A")
	for _, line := range strings.Split(git(t, root, "ls-files", "-s"), "\n") {
		f := strings.Fields(line)
		p := line[strings.IndexByte(line, '\t')+1:]
		e, _ := s.Get(p)
		if e.ModeString() != f[0] || e.ID != f[1] {
			t.Errorf("%s: snapshot %s %s, index %s %s", p, e.ModeString(), e.ID, f[0], f[1])
		}
	}
}

// Git records a file as executable when the owner may execute it. Other
// execute bits alone do not make it 100755.
func TestFromWorktreeExecBitFollowsGit(t *testing.T) {
	root := newRepo(t)
	perms := map[string]os.FileMode{"u": 0o744, "g": 0o654, "o": 0o645, "none": 0o644, "ro": 0o444, "all": 0o777}
	for name, perm := range perms {
		put(t, root, name, []byte(name), perm)
	}
	s := freeze(t, root, nil)
	git(t, root, "add", "-A")
	for _, line := range strings.Split(git(t, root, "ls-files", "-s"), "\n") {
		f := strings.Fields(line)
		e, _ := s.Get(f[3])
		if e.ModeString() != f[0] {
			t.Errorf("%s (perm %o): snapshot mode %s, git mode %s", f[3], perms[f[3]], e.ModeString(), f[0])
		}
	}
}

func TestBaseDirectoryMatchesSnapshotAndStartsUnread(t *testing.T) {
	root := newRepo(t)
	put(t, root, "a.txt", []byte("a\n"), 0o644)
	put(t, root, "src/b.go", []byte("package b\n"), 0o644)
	put(t, root, "src/deep/c", bytes.Repeat([]byte("c"), 70000), 0o755)
	put(t, root, "empty", nil, 0o644)
	symlink(t, root, "a.txt", "l")
	git(t, root, "add", "a.txt")
	git(t, root, "commit", "-qm", "c")

	s := freeze(t, root, nil)
	var onDisk []string
	err := filepath.Walk(s.Dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(s.Dir, p)
		onDisk = append(onDisk, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(onDisk)
	if strings.Join(onDisk, ",") != strings.Join(s.Paths(), ",") {
		t.Fatalf("base holds %q, snapshot has %q", onDisk, s.Paths())
	}
	// Check atimes before anything reads the files for comparison.
	for _, p := range s.Paths() {
		fi, err := os.Lstat(filepath.Join(s.Dir, p))
		if err != nil {
			t.Fatal(err)
		}
		if fsx.WasAccessed(fi) {
			t.Errorf("%s starts read in base directory (atime %v)", p, fsx.Atime(fi))
		}
	}
	for _, p := range s.Paths() {
		e, _ := s.Get(p)
		if e.Mode == gitx.ModeSymlink {
			continue
		}
		got, err := os.ReadFile(filepath.Join(s.Dir, p))
		if err != nil {
			t.Fatal(err)
		}
		want, _ := os.ReadFile(filepath.Join(root, p))
		if !bytes.Equal(got, want) {
			t.Errorf("%s: base bytes differ", p)
		}
		if gitx.BlobID("sha1", got) != e.ID {
			t.Errorf("%s: base content does not match id", p)
		}
	}
}

func TestBaseDirectoryIsolatedFromLaterEdits(t *testing.T) {
	root := newRepo(t)
	put(t, root, "keep.txt", []byte("keep\n"), 0o644)
	put(t, root, "edit.txt", []byte("before\n"), 0o644)
	put(t, root, "append.txt", []byte("before\n"), 0o644)
	put(t, root, "inplace.txt", []byte("0123456789\n"), 0o644)
	put(t, root, "del.txt", []byte("del\n"), 0o644)
	put(t, root, "dir/x", []byte("x\n"), 0o644)
	s := freeze(t, root, nil)
	ids := map[string]string{}
	for _, p := range s.Paths() {
		e, _ := s.Get(p)
		ids[p] = e.ID
	}
	before := map[string][]byte{}
	for _, p := range s.Paths() {
		before[p], _ = os.ReadFile(filepath.Join(root, p))
	}

	put(t, root, "edit.txt", []byte("after\n"), 0o644)
	f, _ := os.OpenFile(filepath.Join(root, "append.txt"), os.O_WRONLY|os.O_APPEND, 0)
	f.WriteString("more\n")
	f.Close()
	f, _ = os.OpenFile(filepath.Join(root, "inplace.txt"), os.O_WRONLY, 0)
	f.WriteAt([]byte("XY"), 3)
	f.Close()
	os.Remove(filepath.Join(root, "del.txt"))
	os.RemoveAll(filepath.Join(root, "dir"))

	for _, p := range s.Paths() {
		e, _ := s.Get(p)
		if e.ID != ids[p] {
			t.Errorf("%s: id changed", p)
		}
		got, err := os.ReadFile(filepath.Join(s.Dir, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if !bytes.Equal(got, before[p]) {
			t.Errorf("%s: base content changed to %q", p, got)
		}
	}
}

func TestFromTreeMatchesWorktree(t *testing.T) {
	root := newRepo(t)
	put(t, root, "a.txt", []byte("a\n"), 0o644)
	put(t, root, "bin/run", []byte("#!/bin/sh\n"), 0o755)
	put(t, root, "dir/sub/deep.txt", []byte("deep\n"), 0o644)
	put(t, root, "dir/nul", []byte("\x00\x01"), 0o644)
	symlink(t, root, "../a.txt", "dir/link")
	git(t, root, "add", "-A")
	git(t, root, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("ab", 20)+",sub")
	git(t, root, "commit", "-qm", "c")

	tree, err := FromTree(root, "HEAD", nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := freeze(t, root, nil)
	if tree.Dir != "" {
		t.Errorf("tree snapshot Dir = %q", tree.Dir)
	}
	if tree.Source != "HEAD" || tree.Format != "sha1" {
		t.Errorf("Source=%q Format=%q", tree.Source, tree.Format)
	}
	if _, ok := tree.Get("sub"); ok {
		t.Error("gitlink in tree snapshot")
	}
	if _, ok := wt.Get("sub"); ok {
		t.Error("gitlink in work-tree snapshot")
	}
	if strings.Join(tree.Paths(), ",") != strings.Join(wt.Paths(), ",") {
		t.Fatalf("tree paths %q, work tree paths %q", tree.Paths(), wt.Paths())
	}
	for _, p := range tree.Paths() {
		a, _ := tree.Get(p)
		b, _ := wt.Get(p)
		if a != b {
			t.Errorf("%s: tree %+v, work tree %+v", p, a, b)
		}
	}

	skipped, err := FromTree(root, "HEAD", func(p string) bool { return strings.HasPrefix(p, "dir/") })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(skipped.Paths(), ",") != "a.txt,bin/run" {
		t.Errorf("skip: %q", skipped.Paths())
	}
	if _, err := FromTree(root, "no-such-rev", nil); err == nil {
		t.Error("FromTree with a bad revision succeeded")
	}
}

func TestSHA256Repository(t *testing.T) {
	isolateGit(t)
	probe := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--object-format=sha256", probe).CombinedOutput(); err != nil {
		t.Skipf("git cannot create sha256 repositories: %v %s", err, out)
	}
	root := newRepo(t, "--object-format=sha256")
	put(t, root, "a.txt", []byte("a\n"), 0o644)
	put(t, root, "x.sh", []byte("#!/bin/sh\n"), 0o755)
	symlink(t, root, "a.txt", "l")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	s := freeze(t, root, nil)
	if s.Format != "sha256" {
		t.Fatalf("format %q", s.Format)
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	tree, err := FromTree(root, "HEAD", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Paths() {
		e, _ := s.Get(p)
		if !hex64.MatchString(e.ID) {
			t.Errorf("%s: id %q is not 64 hex", p, e.ID)
		}
		if e.Mode != gitx.ModeSymlink {
			if want := hashObject(t, root, p); e.ID != want {
				t.Errorf("%s: id %s, want %s", p, e.ID, want)
			}
		}
		if te, _ := tree.Get(p); te != e {
			t.Errorf("%s: tree %+v, work tree %+v", p, te, e)
		}
	}
}

func TestOddPathNames(t *testing.T) {
	root := newRepo(t)
	names := []string{"with space.txt", "dir with space/f", "ünïcødé/日本.txt", "-leading-dash", "-dir/-x", "tab\there", "quote\"s", "new\nline"}
	for _, n := range names {
		put(t, root, n, []byte(n), 0o644)
	}
	git(t, root, "add", "--", ".")
	git(t, root, "commit", "-qm", "c")
	s := freeze(t, root, nil)
	tree, err := FromTree(root, "HEAD", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		e, ok := s.Get(n)
		if !ok {
			t.Errorf("%q missing; have %q", n, s.Paths())
			continue
		}
		if e.ID != gitx.BlobID("sha1", []byte(n)) {
			t.Errorf("%q: wrong id", n)
		}
		if got, _ := os.ReadFile(filepath.Join(s.Dir, n)); string(got) != n {
			t.Errorf("%q: base content %q", n, got)
		}
		if te, _ := tree.Get(n); te != e {
			t.Errorf("%q: tree %+v, work tree %+v", n, te, e)
		}
	}
}

// Untracked nested repositories and work-tree paths that are not files are
// left out rather than failing the snapshot.
func TestNestedRepositoryAndNonFiles(t *testing.T) {
	root := newRepo(t)
	put(t, root, "a", []byte("a"), 0o644)
	nested := filepath.Join(root, "nested")
	os.MkdirAll(nested, 0o755)
	git(t, nested, "init", "-q")
	put(t, root, "nested/inner.txt", []byte("i"), 0o644)
	// A tracked file replaced by a directory.
	put(t, root, "becomes-dir", []byte("f"), 0o644)
	git(t, root, "add", "a", "becomes-dir")
	git(t, root, "commit", "-qm", "c")
	os.Remove(filepath.Join(root, "becomes-dir"))
	put(t, root, "becomes-dir/child", []byte("c"), 0o644)
	s := freeze(t, root, nil)
	t.Logf("paths: %q", s.Paths())
	for _, p := range s.Paths() {
		if strings.HasPrefix(p, "nested") {
			t.Errorf("nested repository content in snapshot: %q", p)
		}
		if p == "becomes-dir" {
			t.Errorf("directory listed as a file")
		}
	}
	if _, ok := s.Get("becomes-dir/child"); !ok {
		t.Errorf("untracked file in the new directory missing")
	}
}

// On a case-insensitive file system a repository with paths that differ only
// in case cannot be checked out faithfully. The snapshot must fail rather
// than give both paths the same content.
func TestCaseCollision(t *testing.T) {
	root := newRepo(t)
	put(t, root, "a.txt", []byte("lower"), 0o644)
	if _, err := os.Stat(filepath.Join(root, "A.TXT")); err != nil {
		t.Skip("case-sensitive file system")
	}
	upper := strings.TrimSpace(gitInput(t, root, "UPPER", "hash-object", "-w", "--stdin"))
	git(t, root, "add", "a.txt")
	git(t, root, "update-index", "--add", "--cacheinfo", "100644,"+upper+",A.TXT")
	s, err := FromWorktree(root, baseDir(t), nil)
	if err == nil {
		a, _ := s.Get("a.txt")
		b, _ := s.Get("A.TXT")
		t.Logf("case collision: snapshot built with a.txt=%s A.TXT=%s (index says A.TXT=%s)", a.ID, b.ID, upper)
		if b.ID != "" && b.ID != upper {
			t.Errorf("A.TXT got the content of a.txt")
		}
		return
	}
	t.Logf("case collision fails the snapshot: %v", err)
}

func gitInput(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestFromWorktreeRequiresRepository(t *testing.T) {
	isolateGit(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	if _, err := FromWorktree(t.TempDir(), baseDir(t), nil); err == nil {
		t.Error("FromWorktree outside a repository succeeded")
	}
}

// --- Scoped -------------------------------------------------------------

func entriesSnap(entries ...Entry) *Snapshot { return newSnapshot("sha1", "", "test", entries) }

func file(p, content string) Entry {
	return Entry{Path: p, Mode: gitx.ModeFile, ID: gitx.BlobID("sha1", []byte(content))}
}

func with(base []Entry, change func([]Entry) []Entry) *Snapshot {
	cp := append([]Entry(nil), base...)
	return entriesSnap(change(cp)...)
}

func scope(s *Snapshot, patterns ...string) *Scoped {
	return s.Scope(glob.MustCompile(patterns))
}

func listing(t *testing.T, sc *Scoped, dir string) string {
	t.Helper()
	h, ok := sc.ListingHash(dir)
	if !ok {
		t.Fatalf("no listing for %q", dir)
	}
	return h
}

var scopeBase = []Entry{
	file("README", "r"),
	file("src/a.go", "a"),
	file("src/b.go", "b"),
	{Path: "src/run.sh", Mode: gitx.ModeExec, ID: gitx.BlobID("sha1", []byte("x"))},
	{Path: "src/link", Mode: gitx.ModeSymlink, ID: gitx.BlobID("sha1", []byte("a.go"))},
	file("src/sub/c.go", "c"),
	file("src/sub/deeper/d.go", "d"),
	file("src/gen/g.go", "g"),
	file("src/gen/inner/h.go", "h"),
	file("other/o.go", "o"),
}

func TestScopedSelection(t *testing.T) {
	sc := scope(entriesSnap(scopeBase...), "src", "!src/gen/**")
	wantPaths := []string{"src/a.go", "src/b.go", "src/link", "src/run.sh", "src/sub/c.go", "src/sub/deeper/d.go"}
	if got := sc.Paths(); strings.Join(got, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("Paths = %q", got)
	}
	for _, p := range wantPaths {
		if !sc.Has(p) {
			t.Errorf("Has(%q) false", p)
		}
	}
	for _, p := range []string{"README", "src/gen/g.go", "src/gen/inner/h.go", "other/o.go", "src", "src/sub", ""} {
		if sc.Has(p) {
			t.Errorf("Has(%q) true", p)
		}
	}
	wantDirs := []string{"", "src", "src/sub", "src/sub/deeper"}
	if got := sc.Dirs(); strings.Join(got, "|") != strings.Join(wantDirs, "|") {
		t.Errorf("Dirs = %q, want %q", got, wantDirs)
	}
	for _, d := range []string{"src/gen", "src/gen/inner", "other"} {
		if _, ok := sc.ListingHash(d); ok {
			t.Errorf("out-of-scope directory %q has a listing", d)
		}
	}
	for _, d := range wantDirs {
		if _, ok := sc.ListingHash(d); !ok {
			t.Errorf("no listing for %q", d)
		}
	}
	// A directory whose files are all out of scope, but with an in-scope
	// subdirectory, still has a listing.
	sc2 := scope(entriesSnap(scopeBase...), "src/sub/deeper")
	if _, ok := sc2.ListingHash("src/sub"); !ok {
		t.Error("src/sub has an in-scope subdirectory but no listing")
	}
	if got := sc2.Dirs(); strings.Join(got, "|") != "|src|src/sub|src/sub/deeper" {
		t.Errorf("Dirs = %q", got)
	}
	// Empty scope: only the root, with an (empty) listing.
	sc3 := scope(entriesSnap(scopeBase...), "nothing")
	if len(sc3.Paths()) != 0 || strings.Join(sc3.Dirs(), "|") != "" || len(sc3.Dirs()) != 1 {
		t.Errorf("empty scope: paths %q dirs %q", sc3.Paths(), sc3.Dirs())
	}
}

func TestListingHash(t *testing.T) {
	pat := []string{"src", "!src/gen/**"}
	base := scope(entriesSnap(scopeBase...), pat...)
	dirs := []string{"", "src", "src/sub", "src/sub/deeper"}

	type change struct {
		name    string
		snap    *Snapshot
		changed []string // directories whose listing must change; the rest must not
	}
	replace := func(old string, e ...Entry) func([]Entry) []Entry {
		return func(es []Entry) []Entry {
			out := es[:0]
			for _, x := range es {
				if x.Path != old {
					out = append(out, x)
				}
			}
			return append(out, e...)
		}
	}
	add := func(e ...Entry) func([]Entry) []Entry { return func(es []Entry) []Entry { return append(es, e...) } }

	cases := []change{
		{"add file", with(scopeBase, add(file("src/new.go", "n"))), []string{"src"}},
		{"remove file", with(scopeBase, replace("src/b.go")), []string{"src"}},
		{"rename file", with(scopeBase, replace("src/b.go", file("src/bb.go", "b"))), []string{"src"}},
		{"content change", with(scopeBase, replace("src/b.go", file("src/b.go", "B!"))), nil},
		{"mode change", with(scopeBase, replace("src/run.sh", Entry{Path: "src/run.sh", Mode: gitx.ModeFile, ID: gitx.BlobID("sha1", []byte("x"))})), nil},
		{"file becomes symlink", with(scopeBase, replace("src/b.go", Entry{Path: "src/b.go", Mode: gitx.ModeSymlink, ID: "x"})), []string{"src"}},
		{"file replaced by dir", with(scopeBase, replace("src/b.go", file("src/b.go/inside", "i"))), []string{"src"}},
		{"deeper add", with(scopeBase, add(file("src/sub/deeper/e.go", "e"))), []string{"src/sub/deeper"}},
		{"deeper new dir", with(scopeBase, add(file("src/sub/deeper/x/y.go", "y"))), []string{"src/sub/deeper"}},
		{"new subdir", with(scopeBase, add(file("src/newdir/f.go", "f"))), []string{"src"}},
		{"out of scope dir", with(scopeBase, add(file("other/p.go", "p"))), nil},
		{"excluded subtree", with(scopeBase, add(file("src/gen/new.go", "n"))), nil},
		{"root file out of scope", with(scopeBase, add(file("ROOT2", "x"))), nil},
		{"remove last file of a dir", with(scopeBase, replace("src/sub/deeper/d.go")), []string{"src/sub", "src/sub/deeper"}},
	}
	for _, c := range cases {
		sc := scope(c.snap, pat...)
		for _, d := range dirs {
			want := false
			for _, x := range c.changed {
				want = want || x == d
			}
			bh := listing(t, base, d)
			h, ok := sc.ListingHash(d)
			if !ok {
				if !want {
					t.Errorf("%s: %q lost its listing", c.name, d)
				}
				continue
			}
			if got := h != bh; got != want {
				t.Errorf("%s: listing of %q changed=%v, want %v", c.name, d, got, want)
			}
		}
	}
	// Two different directories with the same children do not collide on a
	// separator ambiguity: "ab" vs "a" + "b".
	a := scope(entriesSnap(file("d/ab", "")), "d")
	b := scope(entriesSnap(file("d/a", ""), file("d/b", "")), "d")
	if listing(t, a, "d") == listing(t, b, "d") {
		t.Error("listing hash ambiguous")
	}
}

func TestDigest(t *testing.T) {
	pat := []string{"src", "!src/gen/**"}
	base := scope(entriesSnap(scopeBase...), pat...).Digest()
	if again := scope(entriesSnap(scopeBase...), pat...).Digest(); again != base {
		t.Fatal("digest not deterministic")
	}
	replace := func(old string, e Entry) *Snapshot {
		return with(scopeBase, func(es []Entry) []Entry {
			for i := range es {
				if es[i].Path == old {
					es[i] = e
				}
			}
			return es
		})
	}
	changes := map[string]*Snapshot{
		"content": replace("src/sub/c.go", file("src/sub/c.go", "C")),
		"mode":    replace("src/run.sh", Entry{Path: "src/run.sh", Mode: gitx.ModeFile, ID: gitx.BlobID("sha1", []byte("x"))}),
		"rename":  replace("src/a.go", file("src/A.go", "a")),
		"symlink": replace("src/link", Entry{Path: "src/link", Mode: gitx.ModeSymlink, ID: gitx.BlobID("sha1", []byte("b.go"))}),
		"added":   with(scopeBase, func(es []Entry) []Entry { return append(es, file("src/z", "")) }),
	}
	for name, s := range changes {
		if scope(s, pat...).Digest() == base {
			t.Errorf("%s change inside the scope kept the digest", name)
		}
	}
	same := map[string]*Snapshot{
		"outside":  replace("other/o.go", file("other/o.go", "O")),
		"excluded": replace("src/gen/g.go", file("src/gen/g.go", "G")),
		"root":     with(scopeBase, func(es []Entry) []Entry { return append(es, file("NEW", "")) }),
	}
	for name, s := range same {
		if scope(s, pat...).Digest() != base {
			t.Errorf("%s change outside the scope changed the digest", name)
		}
	}
}

// The scoped listing agrees with the real work-tree layout, so a view's
// directories can be checked against it.
func TestScopeOnRealSnapshot(t *testing.T) {
	root := newRepo(t)
	put(t, root, "src/a", []byte("a"), 0o644)
	put(t, root, "src/gen/g", []byte("g"), 0o644)
	put(t, root, "docs/d", []byte("d"), 0o644)
	s := freeze(t, root, nil)
	sc := scope(s, "src", "!src/gen/**")
	if strings.Join(sc.Paths(), ",") != "src/a" {
		t.Errorf("Paths = %q", sc.Paths())
	}
	if strings.Join(sc.Dirs(), "|") != "|src" {
		t.Errorf("Dirs = %q", sc.Dirs())
	}
}
