package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var (
	badNames = []string{
		"", "../x", "../../../../escape", "a/b", `a\b`, "ABC", "r0123A", "a.json", "a b",
		"a\x00b", "a\nb", ".", "..", "-x", "ü", strings.Repeat("a", 129),
	}
	goodNames = []string{"a", "0", "r" + hexKey("n"), "s" + hexKey("n"), strings.Repeat("z", 128)}
	badKeys   = []string{
		"", "ab", hexKey("k")[:63], hexKey("k") + "0", strings.ToUpper(hexKey("k")),
		"g" + hexKey("k")[1:], "../" + hexKey("k")[3:], "ab/" + hexKey("k")[3:],
	}
)

func TestValidKeyAndName(t *testing.T) {
	for _, n := range badNames {
		if ValidName(n) {
			t.Errorf("ValidName(%q) = true", n)
		}
	}
	for _, n := range goodNames {
		if !ValidName(n) {
			t.Errorf("ValidName(%q) = false", n)
		}
	}
	for _, k := range badKeys {
		if ValidKey(k) {
			t.Errorf("ValidKey(%q) = true", k)
		}
	}
	if !ValidKey(hexKey("k")) {
		t.Errorf("ValidKey(hex) = false")
	}
}

// checkRejects runs every invalid call against s and expects ErrInvalid.
func checkRejects(t *testing.T, s Store) {
	t.Helper()
	key := hexKey("k")
	for _, n := range badNames {
		if err := s.Put(key, n, []byte("x")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Put(name %q) err = %v, want ErrInvalid", s.Name(), n, err)
		}
		if _, err := s.Get(key, n); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Get(name %q) err = %v, want ErrInvalid", s.Name(), n, err)
		}
	}
	for _, k := range badKeys {
		if err := s.Put(k, "a", []byte("x")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Put(key %q) err = %v, want ErrInvalid", s.Name(), k, err)
		}
		if _, err := s.Get(k, "a"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Get(key %q) err = %v, want ErrInvalid", s.Name(), k, err)
		}
		if _, err := s.List(k); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: List(key %q) err = %v, want ErrInvalid", s.Name(), k, err)
		}
	}
}

func TestDirRejectsInvalid(t *testing.T) {
	parent := t.TempDir()
	d := NewDir(filepath.Join(parent, "a", "b", "root"))
	checkRejects(t, d)
	// Nothing was written anywhere, inside the root or next to it.
	var files []string
	filepath.WalkDir(parent, func(p string, e os.DirEntry, err error) error {
		if err == nil && p != parent {
			files = append(files, p)
		}
		return nil
	})
	if len(files) != 0 {
		t.Fatalf("invalid calls wrote %v", files)
	}
	// Valid names of every shape work.
	key := hexKey("k")
	for _, n := range goodNames {
		if err := d.Put(key, n, []byte(n)); err != nil {
			t.Fatalf("Put %q: %v", n, err)
		}
		if b, err := d.Get(key, n); err != nil || string(b) != n {
			t.Fatalf("Get %q = %q, %v", n, b, err)
		}
	}
	if got := mustList(t, d, key); len(got) != len(goodNames) {
		t.Fatalf("List = %v", got)
	}
}

func TestDirListSkipsInvalidNames(t *testing.T) {
	d := NewDir(t.TempDir())
	key := hexKey("k")
	if err := d.Put(key, "r1", []byte("x")); err != nil {
		t.Fatal(err)
	}
	dir := d.keyDir(key)
	for _, f := range []string{"UPPER.json", "a-b.json", "a.b.json", strings.Repeat("a", 129) + ".json", ".json", "r2.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustList(t, d, key); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Fatalf("List = %v, want [r1]", got)
	}
}

func TestMultiRejectsInvalid(t *testing.T) {
	a := newFake("a")
	m := &Multi{Stores: []Store{a}}
	checkRejects(t, m)
	if len(a.data) != 0 || len(a.ids) != 0 {
		t.Fatalf("invalid calls reached the inner store: %v", a.data)
	}
	// Invalid names an inner store returns are dropped.
	key := hexKey("k")
	a.ids[key] = []string{"r1", "../x", "BAD", "r2"}
	if got := mustList(t, m, key); !reflect.DeepEqual(got, []string{"r1", "r2"}) {
		t.Fatalf("List = %v", got)
	}
}

func TestGitRejectsInvalid(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	g := newGitStore(t, remote)
	checkRejects(t, g)
	g.mu.Lock()
	n := len(g.pending)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("invalid Put left %d pending entries", n)
	}
	if err := g.Flush(); err != nil {
		t.Fatal(err)
	}
	if out := git(t, remote, "for-each-ref"); out != "" {
		t.Fatalf("remote has refs after invalid Puts only: %s", out)
	}
	key := hexKey("k")
	for _, n := range goodNames {
		if err := g.Put(key, n, []byte(n)); err != nil {
			t.Fatalf("Put %q: %v", n, err)
		}
	}
	if err := g.Flush(); err != nil {
		t.Fatal(err)
	}
	b := newGitStore(t, remote)
	if got := mustList(t, b, key); !reflect.DeepEqual(got, sorted(goodNames)) {
		t.Fatalf("List = %v", got)
	}
	for _, n := range goodNames {
		mustGet(t, b, key, n, []byte(n))
	}
}

// Entries in the remote tree whose path is not a valid entry are not
// listed, and survive later flushes untouched.
func TestGitListSkipsInvalidNames(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key := hexKey("k")
	a.Put(key, "r1", []byte("ok"))
	odd := []string{
		"r/" + key[:2] + "/" + key + "/UPPER.json",
		"r/" + key[:2] + "/" + key + "/a-b.json",
		"r/zz/" + key + "/r2.json", // wrong shard
		"r/" + key[:2] + "/" + key + "/r3.txt",
		"README",
	}
	a.mu.Lock()
	for _, p := range odd {
		a.pending[p] = []byte("odd")
	}
	a.mu.Unlock()
	a.SetExpiry(func(string) bool { return false })
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	b := newGitStore(t, remote)
	if got := mustList(t, b, key); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Fatalf("List = %v, want [r1]", got)
	}
	b.SetExpiry(func(n string) bool { return n == "r1" })
	b.Put(key, "r5", []byte("x"))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	want := append([]string{recordPath(key, "r5")}, odd...)
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, sorted(want)) {
		t.Fatalf("remote tree = %v\nwant %v", got, sorted(want))
	}
}
