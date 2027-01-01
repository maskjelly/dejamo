package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// hexKey returns a realistic 64-hex-char key or id derived from s.
func hexKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum)
}

func TestDirPutListGet(t *testing.T) {
	d := NewDir(t.TempDir())
	key, id := hexKey("key"), hexKey("id")
	data := []byte(`{"a":1}`)
	if err := d.Put(key, id, data); err != nil {
		t.Fatal(err)
	}
	ids, err := d.List(key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("List = %v, want [%s]", ids, id)
	}
	got, err := d.Get(key, id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Get = %q, want %q", got, data)
	}
	if _, err := d.Get(key, hexKey("other")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get of missing id: err = %v, want ErrNotExist", err)
	}
	// Layout is shared with the git store.
	if _, err := os.Stat(filepath.Join(d.root, "r", key[:2], key, id+".json")); err != nil {
		t.Fatalf("record not at expected path: %v", err)
	}
}

func TestDirListUnknownKey(t *testing.T) {
	d := NewDir(t.TempDir())
	ids, err := d.List(hexKey("nothing"))
	if err != nil || len(ids) != 0 {
		t.Fatalf("List = %v, %v; want empty, nil", ids, err)
	}
	// Also when the root itself does not exist.
	d = NewDir(filepath.Join(t.TempDir(), "missing"))
	ids, err = d.List(hexKey("nothing"))
	if err != nil || len(ids) != 0 {
		t.Fatalf("List on missing root = %v, %v; want empty, nil", ids, err)
	}
}

func TestDirListNewestFirst(t *testing.T) {
	d := NewDir(t.TempDir())
	key := hexKey("key")
	ids := []string{hexKey("old"), hexKey("mid"), hexKey("new")}
	base := time.Now().Add(-time.Hour)
	for i, id := range ids {
		if err := d.Put(key, id, []byte(id)); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d.root, filepath.FromSlash(recordPath(key, id)))
		mt := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.List(key)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{ids[2], ids[1], ids[0]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("List = %v, want newest first %v", got, want)
	}
}

func TestDirPutOverwritesAtomicallyNoTemp(t *testing.T) {
	d := NewDir(t.TempDir())
	key, id := hexKey("key"), hexKey("id")
	if err := d.Put(key, id, []byte("first version, longer")); err != nil {
		t.Fatal(err)
	}
	if err := d.Put(key, id, []byte("second")); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(key, id)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("Get after overwrite = %q", got)
	}
	ids, _ := d.List(key)
	if len(ids) != 1 {
		t.Fatalf("List after overwrite = %v, want one id", ids)
	}
	err = filepath.WalkDir(d.root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !strings.HasSuffix(p, ".json") {
			t.Errorf("leftover file %s", p)
		}
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("leftover temporary file %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDirListIgnoresTempFiles(t *testing.T) {
	// A crashed writer may leave a temporary file; it must not be listed.
	d := NewDir(t.TempDir())
	key, id := hexKey("key"), hexKey("id")
	if err := d.Put(key, id, []byte("x")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d.root, "r", key[:2], key)
	if err := os.WriteFile(filepath.Join(dir, ".tmp-123"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	ids, err := d.List(key)
	if err != nil || !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("List = %v, %v", ids, err)
	}
}

// fakeStore is a map-backed Store whose operations can be made to fail.
type fakeStore struct {
	name    string
	ids     map[string][]string
	data    map[string][]byte
	failAll error
	flushes int
}

func newFake(name string) *fakeStore {
	return &fakeStore{name: name, ids: map[string][]string{}, data: map[string][]byte{}}
}

func (f *fakeStore) Name() string { return f.name }
func (f *fakeStore) List(key string) ([]string, error) {
	if f.failAll != nil {
		return nil, f.failAll
	}
	return append([]string(nil), f.ids[key]...), nil
}
func (f *fakeStore) Get(key, id string) ([]byte, error) {
	if f.failAll != nil {
		return nil, f.failAll
	}
	b, ok := f.data[key+"/"+id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}
func (f *fakeStore) Put(key, id string, data []byte) error {
	if f.failAll != nil {
		return f.failAll
	}
	if _, ok := f.data[key+"/"+id]; !ok {
		f.ids[key] = append(f.ids[key], id)
	}
	f.data[key+"/"+id] = data
	return nil
}
func (f *fakeStore) Flush() error {
	f.flushes++
	return f.failAll
}

func TestMultiListUnionInStoreOrder(t *testing.T) {
	a, b := newFake("a"), newFake("b")
	key := hexKey("k")
	i1, i2, i3, i4 := hexKey("1"), hexKey("2"), hexKey("3"), hexKey("4")
	a.Put(key, i2, []byte("a2"))
	a.Put(key, i1, []byte("a1"))
	b.Put(key, i1, []byte("b1"))
	b.Put(key, i3, []byte("b3"))
	b.Put(key, i4, []byte("b4"))
	m := &Multi{Stores: []Store{a, b}}
	ids, err := m.List(key)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{i2, i1, i3, i4}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("List = %v, want %v", ids, want)
	}
	if m.Name() != "a + b" {
		t.Fatalf("Name = %q", m.Name())
	}
}

func TestMultiGetFallsThrough(t *testing.T) {
	a, b := newFake("a"), newFake("b")
	key, id := hexKey("k"), hexKey("i")
	b.Put(key, id, []byte("from b"))
	m := &Multi{Stores: []Store{a, b}}
	got, err := m.Get(key, id)
	if err != nil || string(got) != "from b" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	// First store wins when both have it.
	a.Put(key, id, []byte("from a"))
	got, err = m.Get(key, id)
	if err != nil || string(got) != "from a" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if _, err := m.Get(key, hexKey("missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get missing: %v", err)
	}
	if _, err := (&Multi{}).Get(key, id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get on empty Multi: %v", err)
	}
}

func TestMultiPutWritesEverywhere(t *testing.T) {
	a, b := newFake("a"), newFake("b")
	key, id := hexKey("k"), hexKey("i")
	m := &Multi{Stores: []Store{a, b}}
	if err := m.Put(key, id, []byte("x")); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*fakeStore{a, b} {
		if got, err := s.Get(key, id); err != nil || string(got) != "x" {
			t.Fatalf("%s: Get = %q, %v", s.name, got, err)
		}
	}
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	if a.flushes != 1 || b.flushes != 1 {
		t.Fatalf("flushes = %d, %d", a.flushes, b.flushes)
	}
}

func TestMultiFailingStore(t *testing.T) {
	bad1, good, bad2 := newFake("bad1"), newFake("good"), newFake("bad2")
	err1, err2 := errors.New("boom1"), errors.New("boom2")
	bad1.failAll, bad2.failAll = err1, err2
	key, id := hexKey("k"), hexKey("i")
	good.Put(key, id, []byte("ok"))
	m := &Multi{Stores: []Store{bad1, good, bad2}}

	ids, err := m.List(key)
	if err != nil || !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("List = %v, %v; failing store hid the good one", ids, err)
	}
	got, err := m.Get(key, id)
	if err != nil || string(got) != "ok" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	// With nothing anywhere, the error comes through.
	if _, err := m.List(hexKey("other")); !errors.Is(err, err1) {
		t.Fatalf("List with no results: err = %v, want boom1", err)
	}

	id2 := hexKey("i2")
	err = m.Put(key, id2, []byte("new"))
	if !errors.Is(err, err1) || !strings.Contains(err.Error(), "bad1") {
		t.Fatalf("Put err = %v, want first error (bad1)", err)
	}
	if got, err := good.Get(key, id2); err != nil || string(got) != "new" {
		t.Fatalf("good store missed the write: %q, %v", got, err)
	}
	err = m.Flush()
	if !errors.Is(err, err1) {
		t.Fatalf("Flush err = %v, want first error", err)
	}
	if good.flushes != 1 || bad2.flushes != 1 {
		t.Fatalf("Flush stopped early: good=%d bad2=%d", good.flushes, bad2.flushes)
	}
}

func TestOpen(t *testing.T) {
	root := t.TempDir()
	s, err := Open("dir:rel/records", root)
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := s.(*Dir); !ok || d.root != filepath.Join(root, "rel", "records") {
		t.Fatalf("dir:rel = %#v", s)
	}
	abs := filepath.Join(t.TempDir(), "abs")
	s, err = Open("dir:"+abs, root)
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := s.(*Dir); !ok || d.root != abs {
		t.Fatalf("dir:/abs = %#v", s)
	}
	s, err = Open("git:origin", root)
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := s.(*Git); !ok || g.remote != "origin" || g.ref != DefaultGitRef || g.repo != root {
		t.Fatalf("git:origin = %#v", s)
	}
	s, err = Open("git:origin#refs/x/y", root)
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := s.(*Git); !ok || g.remote != "origin" || g.ref != "refs/x/y" {
		t.Fatalf("git:origin#refs/x/y = %#v", s)
	}
	for _, bad := range []string{"origin", "/abs/path", "s3:bucket", "", "Dir:x"} {
		if _, err := Open(bad, root); err == nil {
			t.Errorf("Open(%q) succeeded, want error", bad)
		}
	}
}
