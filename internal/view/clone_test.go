package view_test

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/view"
)

// cloneOrSkip copies a prototype, skipping the test where the file system
// cannot copy a tree in one call.
func cloneOrSkip(t *testing.T, p *view.View, dir string) *view.View {
	t.Helper()
	c, err := p.Clone(dir, nil)
	if errors.Is(err, fsx.ErrNoTreeClone) {
		t.Skip("no tree clones on this file system")
	}
	if err != nil {
		if !fsx.TreeClones {
			t.Skipf("no tree clones here: %v", err)
		}
		t.Fatal(err)
	}
	return c
}

func TestCloneStartsUnreadAndTracksItsOwnReads(t *testing.T) {
	f := newFixture(t)
	proto := f.view(t)
	dir := resolvedTempDir(t)
	a := cloneOrSkip(t, proto, filepath.Join(dir, "a"))
	b := cloneOrSkip(t, proto, filepath.Join(dir, "b"))

	if u := probe(t, a); len(f.fileReads(u)) != 0 || len(u.Listed) != 0 {
		t.Fatalf("fresh copy looks used: read %q listed %q", f.fileReads(u), u.Listed)
	}
	if _, err := os.ReadFile(vp(a, "src/a.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(vp(a, "src/sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vp(a, "src/b.txt"), []byte("changed in A"), 0o644); err != nil {
		t.Fatal(err)
	}
	ua, ub := probe(t, a), probe(t, b)
	if r := f.fileReads(ua); !eq(r, []string{"src/a.txt", "src/b.txt"}) {
		t.Errorf("copy A read %q", r)
	}
	if !eq(ua.Listed, []string{"src/sub"}) {
		t.Errorf("copy A listed %q", ua.Listed)
	}
	if r := f.fileReads(ub); len(r) != 0 || len(ub.Listed) != 0 {
		t.Errorf("copy B affected: read %q listed %q", r, ub.Listed)
	}
	if got, _ := os.ReadFile(vp(b, "src/b.txt")); string(got) != "bravo\n" {
		t.Errorf("write in A visible in B: %q", got)
	}
	if got, _ := os.ReadFile(vp(proto, "src/b.txt")); string(got) != "bravo\n" {
		t.Errorf("write in A visible in the prototype: %q", got)
	}
	// The prototype itself still yields clean copies afterwards.
	c := cloneOrSkip(t, proto, filepath.Join(dir, "c"))
	if u := probe(t, c); len(f.fileReads(u)) != 0 || len(u.Listed) != 0 {
		t.Errorf("later copy looks used: read %q listed %q", f.fileReads(u), u.Listed)
	}
}

// A copy must hold exactly the scope, like a view built file by file.
func TestCloneHoldsOnlyTheScope(t *testing.T) {
	f := newFixture(t)
	c := cloneOrSkip(t, f.view(t), filepath.Join(resolvedTempDir(t), "c"))
	for _, p := range []string{"other/o.txt", "top.txt"} {
		if _, err := os.Lstat(vp(c, p)); !os.IsNotExist(err) {
			t.Errorf("%s is outside the scope but exists in the copy (%v)", p, err)
		}
	}
	if got, err := os.ReadFile(vp(c, "src/sub/deep/e.txt")); err != nil || string(got) != "echo\n" {
		t.Errorf("scope file missing in the copy: %q %v", got, err)
	}
	fi, err := os.Lstat(vp(c, "src/script.sh"))
	if err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("executable bit lost in the copy: %v %v", fi, err)
	}
}

// What was added to a prototype after it was built travels to its copies:
// that is how mirrored dependency directories get there.
func TestCloneCarriesAdditions(t *testing.T) {
	f := newFixture(t)
	proto := f.view(t)
	if err := os.MkdirAll(vp(proto, "node_modules/pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../src", vp(proto, "node_modules/pkg/link")); err != nil {
		t.Fatal(err)
	}
	c := cloneOrSkip(t, proto, filepath.Join(resolvedTempDir(t), "c"))
	target, err := os.Readlink(vp(c, "node_modules/pkg/link"))
	if err != nil || target != "../../src" {
		t.Fatalf("link not carried over: %q %v", target, err)
	}
	// The relative link resolves inside the copy, so reading through it is
	// seen there and nowhere else.
	if _, err := os.ReadFile(vp(c, "node_modules/pkg/link/b.txt")); err != nil {
		t.Fatal(err)
	}
	if r := f.fileReads(probe(t, c)); !eq(r, []string{"src/b.txt"}) {
		t.Errorf("copy read %q", r)
	}
	if r := f.fileReads(probe(t, proto)); len(r) != 0 {
		t.Errorf("prototype read %q", r)
	}
}

// A prototype of the whole snapshot is a copy of the snapshot's directory.
func TestPrototypeOfWholeSnapshot(t *testing.T) {
	f := newFixture(t)
	all := f.snap.Scope(glob.MustCompile([]string{"**"}))
	dir := resolvedTempDir(t)
	proto, err := view.Prototype(all, filepath.Join(dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	c := cloneOrSkip(t, proto, filepath.Join(dir, "c"))
	if got, err := os.ReadFile(vp(c, "other/o.txt")); err != nil || string(got) != "outside\n" {
		t.Fatalf("file missing: %q %v", got, err)
	}
	u := probe(t, c)
	var reads []string
	for _, p := range u.Read {
		if !f.links[p] {
			reads = append(reads, p)
		}
	}
	if !eq(reads, []string{"other/o.txt"}) || len(u.Listed) != 0 {
		t.Errorf("read %q listed %q", reads, u.Listed)
	}
}

func TestConcurrentClones(t *testing.T) {
	f := newFixture(t)
	proto := f.view(t)
	dir := resolvedTempDir(t)
	first := cloneOrSkip(t, proto, filepath.Join(dir, "first"))
	_ = first
	const n = 8
	views := make([]*view.View, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			views[i], errs[i] = proto.Clone(filepath.Join(dir, "v"+string(rune('a'+i))), nil)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("copy %d: %v", i, err)
		}
	}
	// Each copy reads a different file; each must report only its own.
	files := []string{"src/a.txt", "src/b.txt", "src/sub/c.txt", "src/sub/d.txt", "src/sub/deep/e.txt", "src/script.sh", "src/empty", "src/a.txt"}
	for i, v := range views {
		if _, err := os.ReadFile(vp(v, files[i])); err != nil {
			t.Fatal(err)
		}
	}
	for i, v := range views {
		want := []string{files[i]}
		if files[i] == "src/empty" {
			want = nil // reading an empty file moves nothing; see TestNotReads
		}
		got := f.fileReads(probe(t, v))
		if files[i] == "src/empty" {
			continue
		}
		if !eq(got, want) {
			t.Errorf("copy %d read %q, want %q", i, got, want)
		}
	}
}
