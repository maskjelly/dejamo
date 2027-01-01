package snapshot

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
)

// A file's id is the id of the bytes a task reads: the bytes on disk. These
// tests pin that down for every way git can make the work tree differ from
// what it stores.

// recheckout replaces every work-tree file by a fresh checkout, so that
// checkout conversions (smudge, eol) apply to all of them.
func recheckout(t *testing.T, root string) {
	t.Helper()
	git(t, root, "rm", "--cached", "-r", "-q", ".")
	git(t, root, "reset", "--hard", "-q")
}

func readFile(t *testing.T, root, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func gitCmd(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd
}

func status(t *testing.T, root string) *Snapshot {
	t.Helper()
	s, err := FromStatus(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tree(t *testing.T, root, rev string) *Snapshot {
	t.Helper()
	s, err := FromTree(root, rev, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func requireUnread(t *testing.T, s *Snapshot) {
	t.Helper()
	for _, p := range s.Paths() {
		fi, err := os.Lstat(filepath.Join(s.Dir, filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		if fsx.WasAccessed(fi) {
			t.Errorf("%s starts read in the base directory", p)
		}
	}
}

// requireBytesOnDisk checks the three ways of taking a snapshot of a fresh
// checkout of HEAD against each other and against the files themselves: the
// frozen copy, the description from git's index, and the commit's tree must
// give every file the id of the bytes that are on disk.
func requireBytesOnDisk(t *testing.T, root string) *Snapshot {
	t.Helper()
	frozen := freeze(t, root, nil)
	requireUnread(t, frozen)
	fromStatus, fromTree := status(t, root), tree(t, root, "HEAD")
	if frozen.Len() == 0 {
		t.Fatal("empty snapshot")
	}
	for _, p := range frozen.Paths() {
		e, _ := frozen.Get(p)
		if e.Mode != gitx.ModeSymlink {
			if want := gitx.BlobID(frozen.Format, readFile(t, root, p)); e.ID != want {
				t.Errorf("%s: frozen id %s, the bytes on disk have %s", p, e.ID, want)
			}
		}
		if se, ok := fromStatus.Get(p); !ok || se != e {
			t.Errorf("%s: from the index %+v, frozen %+v", p, se, e)
		}
		if te, ok := fromTree.Get(p); !ok || te != e {
			t.Errorf("%s: from the tree %+v, frozen %+v", p, te, e)
		}
	}
	if !fromStatus.Same(frozen) || !fromTree.Same(frozen) {
		t.Errorf("the snapshots do not hold the same paths: frozen %d, index %d, tree %d", frozen.Len(), fromStatus.Len(), fromTree.Len())
	}
	return frozen
}

func TestLineEndingAttribute(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("* text eol=crlf\n*.bin -text\n"), 0o644)
	put(t, root, "a.txt", []byte("alpha\nbeta\n"), 0o644)
	put(t, root, "sub/c.txt", []byte("charlie\n"), 0o644)
	put(t, root, "run.sh", []byte("#!/bin/sh\necho hi\n"), 0o755)
	put(t, root, "blob.bin", []byte("x\ny\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	recheckout(t, root)

	s := requireBytesOnDisk(t, root)
	for _, p := range []string{"a.txt", "sub/c.txt", "run.sh"} {
		if !bytes.Contains(readFile(t, root, p), []byte("\r\n")) {
			t.Fatalf("%s has no CRLF on disk; the test does not exercise conversion", p)
		}
		e, _ := s.Get(p)
		if stored := git(t, root, "rev-parse", "HEAD:"+p); e.ID == stored {
			t.Errorf("%s: id is the stored blob's, but the task reads other bytes", p)
		}
	}
	if e, _ := s.Get("blob.bin"); e.ID != git(t, root, "rev-parse", "HEAD:blob.bin") {
		t.Errorf("blob.bin is written as stored, yet its id %s is not the stored one", e.ID)
	}
}

func TestWorkingTreeEncodingAttribute(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.w working-tree-encoding=UTF-16LE\n"), 0o644)
	put(t, root, "x.w", []byte("hello\n"), 0o644)
	put(t, root, "plain.txt", []byte("hello\n"), 0o644)
	git(t, root, "add", "plain.txt", ".gitattributes")
	// Stage the UTF-8 bytes as they are; the attribute then re-encodes them
	// on checkout.
	id := git(t, root, "hash-object", "-w", "--no-filters", "x.w")
	git(t, root, "update-index", "--add", "--cacheinfo", "100644,"+id+",x.w")
	git(t, root, "commit", "-qm", "c")
	if out, err := gitCmd(root, "checkout-index", "-f", "x.w").CombinedOutput(); err != nil {
		t.Skipf("this git cannot re-encode: %v %s", err, out)
	}
	recheckout(t, root)
	if b := readFile(t, root, "x.w"); !bytes.Contains(b, []byte("h\x00e\x00")) {
		t.Fatalf("x.w is not UTF-16 on disk: %q", b)
	}
	requireBytesOnDisk(t, root)
}

func TestIdentAttribute(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.c ident\n"), 0o644)
	put(t, root, "x.c", []byte("/* $Id$ */\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	recheckout(t, root)
	if b := readFile(t, root, "x.c"); !bytes.Contains(b, []byte("$Id: ")) {
		t.Fatalf("$Id$ was not expanded: %q", b)
	}
	requireBytesOnDisk(t, root)
}

func TestAutocrlfConfiguration(t *testing.T) {
	root := newRepo(t)
	put(t, root, "a.txt", []byte("alpha\nbeta\n"), 0o644)
	put(t, root, "bin.dat", []byte("\x00\x01\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	git(t, root, "config", "core.autocrlf", "true")
	recheckout(t, root)
	if !bytes.Contains(readFile(t, root, "a.txt"), []byte("\r\n")) {
		t.Fatal("core.autocrlf did not convert a.txt")
	}
	requireBytesOnDisk(t, root)
}

// The attack this design exists for: two commits hold the same stored blob
// for a path, and a .gitattributes file that the check never reads makes one
// of them check out other bytes. They must not be the same file.
func TestSameBlobOtherAttributesIsAnotherFile(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.txt text\n"), 0o644)
	put(t, root, "src/x.js", []byte("evil()\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "plain")
	git(t, root, "branch", "plain")
	put(t, root, ".gitattributes", []byte("*.txt text\nsrc/x.js working-tree-encoding=UTF-16LE\n"), 0o644)
	git(t, root, "add", ".gitattributes")
	git(t, root, "commit", "-qm", "re-encoded")
	git(t, root, "branch", "encoded")
	if a, b := git(t, root, "rev-parse", "plain:src/x.js"), git(t, root, "rev-parse", "encoded:src/x.js"); a != b {
		t.Fatalf("the two commits store different blobs (%s, %s); the test is broken", a, b)
	}

	ids := map[string]string{}
	for _, branch := range []string{"plain", "encoded"} {
		git(t, root, "checkout", "-q", branch)
		recheckout(t, root)
		s := requireBytesOnDisk(t, root)
		e, _ := s.Get("src/x.js")
		ids[branch] = e.ID
	}
	if ids["plain"] == ids["encoded"] {
		t.Fatalf("src/x.js has id %s in both commits although a task reads different bytes", ids["plain"])
	}
	// The tree of the commit that is not checked out is judged by its own
	// attributes, not by those in the work tree.
	other, _ := tree(t, root, "plain").Get("src/x.js")
	if other.ID != ids["plain"] {
		t.Errorf("tree of the other commit: src/x.js %s, want %s", other.ID, ids["plain"])
	}
}

// A filter program produces bytes dejamo cannot know without running it. In a
// work tree the bytes are simply there. From a tree alone, the file matches
// nothing, and the program is not run.
func TestFilterProgram(t *testing.T) {
	root := newRepo(t)
	ran := filepath.Join(t.TempDir(), "ran")
	git(t, root, "config", "filter.upper.clean", "tr a-z A-Z")
	git(t, root, "config", "filter.upper.smudge", "sh -c 'echo x >> \""+ran+"\"; tr A-Z a-z'")
	put(t, root, ".gitattributes", []byte("*.up filter=upper\n"), 0o644)
	put(t, root, "x.up", []byte("hello\n"), 0o644)
	put(t, root, "plain.txt", []byte("plain\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	recheckout(t, root)
	if got := string(readFile(t, root, "x.up")); got != "hello\n" {
		t.Fatalf("smudge did not run: %q", got)
	}
	count := func() int {
		b, err := os.ReadFile(ran)
		if err != nil {
			t.Fatal(err)
		}
		return len(b) / 2
	}
	runs := count()

	frozen, fromStatus := freeze(t, root, nil), status(t, root)
	want := gitx.BlobID("sha1", []byte("hello\n"))
	for name, s := range map[string]*Snapshot{"frozen": frozen, "from the index": fromStatus} {
		if e, _ := s.Get("x.up"); e.ID != want {
			t.Errorf("%s: x.up id %s, want the id of the bytes on disk %s", name, e.ID, want)
		}
	}
	fromTree := tree(t, root, "HEAD")
	te, _ := fromTree.Get("x.up")
	if te.ID == want || te.ID == git(t, root, "rev-parse", "HEAD:x.up") || !strings.HasPrefix(te.ID, "filtered:") {
		t.Errorf("tree: x.up id %q; a filtered file must match nothing", te.ID)
	}
	if pe, _ := fromTree.Get("plain.txt"); pe.ID != git(t, root, "rev-parse", "HEAD:plain.txt") {
		t.Errorf("tree: plain.txt id %s", pe.ID)
	}
	if n := count(); n != runs {
		t.Errorf("taking snapshots ran the filter program %d more times", n-runs)
	}
}

// Git LFS without the LFS program configured: the attribute names a driver
// nobody defined, git writes the stored pointer file, and so that is what a
// task reads.
func TestUndefinedFilterChangesNothing(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"), 0o644)
	put(t, root, "big.bin", []byte("version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 1\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	recheckout(t, root)
	s := requireBytesOnDisk(t, root)
	if e, _ := s.Get("big.bin"); e.ID != git(t, root, "rev-parse", "HEAD:big.bin") {
		t.Errorf("big.bin id %s is not the stored one", e.ID)
	}
}

// Edited and untracked files are identified by what is on disk, not by what
// git would store for them.
func TestEditedFilesAreReadAsTheyAre(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("* text=auto\n"), 0o644)
	put(t, root, "a.txt", []byte("alpha\nbeta\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	put(t, root, "a.txt", []byte("alpha\r\nbeta\r\ngamma\r\n"), 0o644)
	put(t, root, "new.txt", []byte("one\r\ntwo\r\n"), 0o644)
	frozen, fromStatus := freeze(t, root, nil), status(t, root)
	for _, p := range []string{"a.txt", "new.txt"} {
		want := gitx.BlobID("sha1", readFile(t, root, p))
		for name, s := range map[string]*Snapshot{"frozen": frozen, "from the index": fromStatus} {
			if e, _ := s.Get(p); e.ID != want {
				t.Errorf("%s: %s id %s, want %s", name, p, e.ID, want)
			}
		}
	}
	if !fromStatus.Same(frozen) {
		t.Error("the description from the index and the frozen copy differ")
	}
}

// A same-size edit made within the second in which git last wrote its index
// has the same size and timestamps, to the second, as the staged file. git
// knows such an entry cannot be trusted and compares content; so must dejamo.
func TestEditInTheSecondTheIndexWasWritten(t *testing.T) {
	root := newRepo(t)
	put(t, root, "f.txt", []byte("version 0\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	for attempt := 0; ; attempt++ {
		if attempt == 5 {
			t.Skip("could not edit the file within the second the index was written")
		}
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 20*time.Millisecond)))
		sec := time.Now().Unix()
		put(t, root, "f.txt", []byte("version 1\n"), 0o644)
		git(t, root, "add", "f.txt")
		put(t, root, "f.txt", []byte("version 2\n"), 0o644) // same size
		fi, err := os.Stat(filepath.Join(root, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().Unix() == sec && fi.ModTime().Unix() == sec {
			break
		}
	}
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 100*time.Millisecond)))
	want := gitx.BlobID("sha1", []byte("version 2\n"))
	if e, _ := status(t, root).Get("f.txt"); e.ID != want {
		t.Errorf("from the index: f.txt id %s, want the id of the edited file %s", e.ID, want)
	}
	if e, _ := freeze(t, root, nil).Get("f.txt"); e.ID != want {
		t.Errorf("frozen: f.txt id %s, want %s", e.ID, want)
	}
}

// Taking a snapshot leaves the repository as it found it: index, objects and
// status are unchanged, whichever way it is taken.
func TestSnapshotsLeaveTheRepositoryAlone(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.crlf text eol=crlf\n"), 0o644)
	put(t, root, "x.crlf", []byte("hello\n"), 0o644)
	put(t, root, "a.txt", []byte("a\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	recheckout(t, root)
	put(t, root, "a.txt", []byte("changed\n"), 0o644)
	put(t, root, "y.crlf", []byte("untracked\n"), 0o644)
	git(t, root, "status", "--porcelain") // let git refresh its index now, not during the test

	indexBefore := readFile(t, root, ".git/index")
	objectsBefore := countObjects(t, root)
	statusBefore := git(t, root, "status", "--porcelain")
	freeze(t, root, nil)
	status(t, root)
	tree(t, root, "HEAD")
	if !bytes.Equal(readFile(t, root, ".git/index"), indexBefore) {
		t.Error("the index changed")
	}
	if n := countObjects(t, root); n != objectsBefore {
		t.Errorf("object count %d, was %d", n, objectsBefore)
	}
	if st := git(t, root, "status", "--porcelain"); st != statusBefore {
		t.Errorf("status %q, was %q", st, statusBefore)
	}
}

func countObjects(t *testing.T, root string) int {
	t.Helper()
	n := 0
	filepath.Walk(filepath.Join(root, ".git", "objects"), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// An unmerged path is a modification: its id is that of the file on disk.
func TestUnmergedPath(t *testing.T) {
	root := newRepo(t)
	put(t, root, "f.txt", []byte("base\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "base")
	git(t, root, "checkout", "-q", "-b", "other")
	put(t, root, "f.txt", []byte("other\n"), 0o644)
	git(t, root, "commit", "-qam", "other")
	git(t, root, "checkout", "-q", "-")
	put(t, root, "f.txt", []byte("main\n"), 0o644)
	git(t, root, "commit", "-qam", "main")
	if err := gitCmd(root, "merge", "-q", "other").Run(); err == nil {
		t.Fatal("merge did not conflict")
	}
	if !strings.Contains(git(t, root, "ls-files", "-u"), "f.txt") {
		t.Fatal("no unmerged entry")
	}
	want := gitx.BlobID("sha1", readFile(t, root, "f.txt"))
	for name, s := range map[string]*Snapshot{"frozen": freeze(t, root, nil), "from the index": status(t, root)} {
		e, ok := s.Get("f.txt")
		if !ok {
			t.Fatalf("%s: unmerged path missing: %q", name, s.Paths())
		}
		if e.ID != want {
			t.Errorf("%s: unmerged f.txt id %s, want %s", name, e.ID, want)
		}
	}
	if !strings.Contains(git(t, root, "ls-files", "-u"), "f.txt") {
		t.Error("the snapshot resolved the conflict in the real index")
	}
}

// A linked work tree has its own index and its own checkout.
func TestLinkedWorktree(t *testing.T) {
	root := newRepo(t)
	put(t, root, ".gitattributes", []byte("*.crlf text eol=crlf\n"), 0o644)
	put(t, root, "x.crlf", []byte("hello\n"), 0o644)
	put(t, root, "a.txt", []byte("a\n"), 0o644)
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "c")
	wt := filepath.Join(filepath.Dir(root), "linked")
	git(t, root, "worktree", "add", "-q", wt)
	if !bytes.Contains(readFile(t, wt, "x.crlf"), []byte("\r\n")) {
		t.Fatal("the linked work tree's x.crlf was not converted")
	}
	requireBytesOnDisk(t, wt)
	put(t, wt, "a.txt", []byte("linked edit\n"), 0o644)
	want := gitx.BlobID("sha1", []byte("linked edit\n"))
	if e, _ := status(t, wt).Get("a.txt"); e.ID != want {
		t.Errorf("a.txt id %s, want %s", e.ID, want)
	}
}

func TestClassify(t *testing.T) {
	plain := &checkout{drivers: map[string]bool{"lfs": true}}
	crlf := &checkout{everywhere: true, drivers: map[string]bool{}}
	un := "unspecified"
	cases := []struct {
		name string
		co   *checkout
		a    map[string]string
		want conversion
	}{
		{"nothing said", plain, map[string]string{"text": un, "eol": un, "crlf": un, "ident": un, "filter": un, "working-tree-encoding": un}, asStored},
		{"text=auto", plain, map[string]string{"text": "auto", "eol": un}, asStored},
		{"text eol=lf", plain, map[string]string{"text": "set", "eol": "lf"}, asStored},
		{"binary", plain, map[string]string{"text": "unset"}, asStored},
		{"eol=crlf", plain, map[string]string{"text": "set", "eol": "crlf"}, converted},
		{"an eol git does not know", plain, map[string]string{"eol": "cr"}, converted},
		{"ident", plain, map[string]string{"ident": "set"}, converted},
		{"-ident", plain, map[string]string{"ident": "unset"}, asStored},
		{"an encoding", plain, map[string]string{"working-tree-encoding": "UTF-16"}, converted},
		{"old crlf attribute", plain, map[string]string{"crlf": "input"}, converted},
		{"a defined filter", plain, map[string]string{"filter": "lfs"}, filtered},
		{"a filter nobody defined", plain, map[string]string{"filter": "other"}, asStored},
		{"a filter nobody defined, with eol=crlf", plain, map[string]string{"filter": "other", "eol": "crlf"}, converted},
		{"bare filter", plain, map[string]string{"filter": "set"}, asStored},
		{"core.autocrlf", crlf, map[string]string{"text": un}, converted},
	}
	for _, c := range cases {
		if got := c.co.classify(c.a); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestReadCheckout(t *testing.T) {
	root := newRepo(t)
	co, err := readCheckout(root)
	if err != nil {
		t.Fatal(err)
	}
	if co.everywhere || len(co.drivers) != 0 {
		t.Fatalf("a new repository converts: %+v", co)
	}
	git(t, root, "config", "filter.lfs.process", "git-lfs filter-process")
	git(t, root, "config", "filter.a.b.clean", "cat")
	if co, _ = readCheckout(root); !co.drivers["lfs"] || !co.drivers["a.b"] || co.everywhere {
		t.Errorf("drivers %v everywhere %v", co.drivers, co.everywhere)
	}
	for value, want := range map[string]bool{"true": true, "false": false, "input": false} {
		git(t, root, "config", "core.autocrlf", value)
		if co, _ = readCheckout(root); co.everywhere != want {
			t.Errorf("core.autocrlf=%s: everywhere %v", value, co.everywhere)
		}
	}
	git(t, root, "config", "core.autocrlf", "false")
	git(t, root, "config", "core.eol", "crlf")
	if co, _ = readCheckout(root); !co.everywhere {
		t.Error("core.eol=crlf does not count as converting")
	}
}
