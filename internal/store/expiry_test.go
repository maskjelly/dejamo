package store

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// expireX expires every name starting with "x".
func expireX(name string) bool { return strings.HasPrefix(name, "x") }

func TestDirExpiryList(t *testing.T) {
	d := NewDir(t.TempDir())
	key := hexKey("k")
	for _, n := range []string{"r1", "x1", "r2", "x2"} {
		if err := d.Put(key, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	d.SetExpiry(expireX)
	if got := sorted(mustList(t, d, key)); !reflect.DeepEqual(got, []string{"r1", "r2"}) {
		t.Fatalf("List = %v", got)
	}
	d.SetExpiry(nil)
	if got := sorted(mustList(t, d, key)); len(got) != 4 {
		t.Fatalf("List without expiry = %v (List must not delete)", got)
	}
}

func TestDirPutRemovesExpiredSiblings(t *testing.T) {
	d := NewDir(t.TempDir())
	key, other := hexKey("k"), hexKey("other")
	for _, n := range []string{"r1", "x1", "x2"} {
		d.Put(key, n, []byte(n))
		d.Put(other, n, []byte(n))
	}
	d.SetExpiry(expireX)
	if err := d.Put(key, "r2", []byte("r2")); err != nil {
		t.Fatal(err)
	}
	names := func(k string) []string {
		es, _ := os.ReadDir(d.keyDir(k))
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	if got := names(key); !reflect.DeepEqual(got, []string{"r1.json", "r2.json"}) {
		t.Fatalf("key dir after Put = %v", got)
	}
	// Only the directory written into is cleaned.
	if got := names(other); len(got) != 3 {
		t.Fatalf("other key dir = %v, want untouched", got)
	}
	// The entry written is kept even if expired; List still hides it.
	if err := d.Put(key, "x3", []byte("x3")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.keyDir(key), "x3.json")); err != nil {
		t.Fatalf("Put removed the entry it wrote: %v", err)
	}
	if got := sorted(mustList(t, d, key)); !reflect.DeepEqual(got, []string{"r1", "r2"}) {
		t.Fatalf("List = %v", got)
	}
}

func TestDirFlushSweepsOncePerInterval(t *testing.T) {
	root := t.TempDir()
	d := NewDir(root)
	clock := time.Now()
	d.now = func() time.Time { return clock }
	keys := []string{hexKey("a"), hexKey("b"), hexKey("c")}
	put := func(k, n string) {
		t.Helper()
		// Written without expiry so Put does not clean up itself.
		w := NewDir(root)
		if err := w.Put(k, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	put(keys[0], "r1")
	put(keys[0], "x1")
	put(keys[1], "x1") // key b holds only expired entries
	put(keys[1], "x2")
	put(keys[2], "r1")
	// The sweep must not read contents: make an expired file unreadable.
	unreadable := filepath.Join(d.keyDir(keys[0]), "x1.json")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}

	// No expiry set: Flush does nothing, not even the marker.
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, sweepMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker written without expiry: %v", err)
	}

	d.SetExpiry(expireX)
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := allFiles(t, root); !reflect.DeepEqual(got, sorted([]string{
		sweepMarker,
		recordPath(keys[0], "r1"),
		recordPath(keys[2], "r1"),
	})) {
		t.Fatalf("after first sweep: %v", got)
	}
	if _, err := os.Stat(filepath.Join(root, "r", keys[1][:2], keys[1])); !os.IsNotExist(err) {
		t.Fatalf("empty key directory left behind: %v", err)
	}
	if keys[1][:2] != keys[0][:2] && keys[1][:2] != keys[2][:2] {
		if _, err := os.Stat(filepath.Join(root, "r", keys[1][:2])); !os.IsNotExist(err) {
			t.Fatalf("empty shard directory left behind: %v", err)
		}
	}

	// New expired entries within the interval stay.
	put(keys[2], "x9")
	clock = clock.Add(23 * time.Hour)
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.keyDir(keys[2]), "x9.json")); err != nil {
		t.Fatalf("swept twice within 24h: %v", err)
	}
	// Another Dir on the same root (another process) sees the same marker.
	d2 := NewDir(root)
	d2.now = d.now
	d2.SetExpiry(expireX)
	if err := d2.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.keyDir(keys[2]), "x9.json")); err != nil {
		t.Fatalf("second store swept within 24h: %v", err)
	}
	// After 24 hours it is swept.
	clock = clock.Add(2 * time.Hour)
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.keyDir(keys[2]), "x9.json")); !os.IsNotExist(err) {
		t.Fatalf("not swept after 25h: %v", err)
	}
}

func TestDirFlushMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	d := NewDir(root)
	d.SetExpiry(expireX)
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("Flush created the root: %v", err)
	}
}

// Sweeps and Puts from several stores on one root at once never fail and
// never lose a live entry.
func TestDirConcurrentSweepAndPut(t *testing.T) {
	root := t.TempDir()
	const workers, rounds = 6, 40
	var wg sync.WaitGroup
	errs := make(chan error, workers*rounds*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			d := NewDir(root)
			d.sweepEvery = time.Nanosecond // sweep on every Flush
			d.SetExpiry(expireX)
			for i := 0; i < rounds; i++ {
				key := hexKey(fmt.Sprint("k", i%4))
				if err := d.Put(key, fmt.Sprintf("x%d%d", w, i), []byte("old")); err != nil {
					errs <- err
				}
				if err := d.Put(key, fmt.Sprintf("r%d%d", w, i), []byte("live")); err != nil {
					errs <- err
				}
				if err := d.Flush(); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	d := NewDir(root)
	n := 0
	for i := 0; i < 4; i++ {
		for _, name := range mustList(t, d, hexKey(fmt.Sprint("k", i))) {
			if strings.HasPrefix(name, "r") {
				n++
			}
		}
	}
	if n != workers*rounds {
		t.Fatalf("%d live entries, want %d", n, workers*rounds)
	}
}

// allFiles lists the regular files below root, relative and slash-separated.
func allFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestMultiSetExpiryForwards(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	d, g, f := NewDir(t.TempDir()), newGitStore(t, remote), newFake("fake")
	m := &Multi{Stores: []Store{d, g, f}}
	key := hexKey("k")
	for _, n := range []string{"r1", "x1"} {
		if err := m.Put(key, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	m.SetExpiry(expireX)
	for _, s := range []Store{d, g} {
		if got := mustList(t, s, key); !reflect.DeepEqual(got, []string{"r1"}) {
			t.Errorf("%s: List = %v", s.Name(), got)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

// seedRemote publishes entries through a store without expiry.
func seedRemote(t *testing.T, remote string, entries map[string][]string) {
	t.Helper()
	s := newGitStore(t, remote)
	for key, names := range entries {
		for _, n := range names {
			if err := s.Put(key, n, []byte(n)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
}

// checkMemoryMatchesRemote compares the listing of s for keys with the
// remote tree.
func checkMemoryMatchesRemote(t *testing.T, s *Git, remote string, keys []string) {
	t.Helper()
	tree := map[string][]string{}
	for _, p := range remoteFiles(t, remote) {
		if k, n, ok := parseRecordPath(p); ok {
			tree[k] = append(tree[k], n)
		}
	}
	for _, k := range keys {
		if got, want := mustList(t, s, k), sorted(tree[k]); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("List %s = %v, remote tree has %v", k[:8], got, want)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if tip := git(t, remote, "rev-parse", DefaultGitRef); s.tip != tip {
		t.Errorf("tip = %s, remote %s", s.tip, tip)
	}
	var paths []string
	for p := range s.paths {
		paths = append(paths, p)
	}
	if got, want := sorted(paths), remoteFiles(t, remote); !reflect.DeepEqual(got, want) {
		t.Errorf("in-memory paths = %v\nremote tree = %v", got, want)
	}
}

func TestGitExpiry(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k1, k2, k3 := hexKey("k1"), hexKey("k2"), hexKey("k3")
	seedRemote(t, remote, map[string][]string{
		k1: {"r1", "x1", "x2"},
		k2: {"x1"},
		k3: {"s1"},
	})
	a := newGitStore(t, remote)
	a.SetExpiry(expireX)
	if got := mustList(t, a, k1); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Fatalf("List = %v", got)
	}
	a.Put(k1, "x3", []byte("x3"))
	if got := mustList(t, a, k1); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Fatalf("List with expired pending = %v", got)
	}

	// Only expired entries pending: nothing is pushed.
	tip := git(t, remote, "rev-parse", DefaultGitRef)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if now := git(t, remote, "rev-parse", DefaultGitRef); now != tip {
		t.Fatalf("Flush with only expired entries pending pushed")
	}
	if got := len(remoteFiles(t, remote)); got != 5 {
		t.Fatalf("remote tree changed: %d entries", got)
	}

	a.Put(k2, "r2", []byte("r2"))
	a.Put(k1, "x4", []byte("x4"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	want := sorted([]string{recordPath(k1, "r1"), recordPath(k2, "r2"), recordPath(k3, "s1")})
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, want) {
		t.Fatalf("remote tree = %v\nwant %v", got, want)
	}
	if n := git(t, remote, "rev-list", "--count", DefaultGitRef); n != "1" {
		t.Fatalf("rev-list --count = %s", n)
	}
	checkMemoryMatchesRemote(t, a, remote, []string{k1, k2, k3})
	a.SetExpiry(nil) // the in-memory listing itself has dropped them
	if got := mustList(t, a, k1); !reflect.DeepEqual(got, []string{"r1"}) {
		t.Fatalf("List after flush without expiry = %v", got)
	}
	mustGet(t, a, k2, "r2", []byte("r2"))
	mustGet(t, a, k3, "s1", []byte("s1"))

	// Nothing pending: Flush does nothing even with new expired entries.
	a.SetExpiry(func(n string) bool { return n == "s1" })
	tip = git(t, remote, "rev-parse", DefaultGitRef)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if now := git(t, remote, "rev-parse", DefaultGitRef); now != tip {
		t.Fatalf("Flush with nothing pending pushed")
	}
}

// Two writers race. A expires entries that B still lists; both end up
// published and the expired entries stay gone.
func TestGitExpiryRace(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k := hexKey("k")
	seedRemote(t, remote, map[string][]string{k: {"r0", "x0", "x1"}})
	a, b := newGitStore(t, remote), newGitStore(t, remote)
	mustList(t, a, k)
	if got := mustList(t, b, k); !reflect.DeepEqual(got, []string{"r0", "x0", "x1"}) {
		t.Fatalf("B List = %v", got)
	}
	a.SetExpiry(expireX)
	a.Put(k, "ra", []byte("a"))
	b.Put(k, "rb", []byte("b"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	// B's lease is stale; it must rebuild from A's tree.
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	want := sorted([]string{recordPath(k, "r0"), recordPath(k, "ra"), recordPath(k, "rb")})
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, want) {
		t.Fatalf("remote tree = %v\nwant %v", got, want)
	}
	checkMemoryMatchesRemote(t, b, remote, []string{k})
}

func TestGitExpiryConcurrentWriters(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	keys := []string{hexKey("k0"), hexKey("k1")}
	seed := map[string][]string{}
	for _, k := range keys {
		seed[k] = []string{"x0", "x1", "x2", "r0"}
	}
	seedRemote(t, remote, seed)
	const writers = 6
	stores := make([]*Git, writers)
	for w := range stores {
		stores[w] = newGitStore(t, remote)
		mustList(t, stores[w], keys[0]) // everyone loads the old tree
		if w%2 == 0 {
			stores[w].SetExpiry(expireX)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, writers)
	var want []string
	for _, k := range keys {
		want = append(want, recordPath(k, "r0"))
	}
	for w, s := range stores {
		for j := 0; j < 3; j++ {
			k := keys[j%2]
			n := fmt.Sprintf("r%d%d", w+1, j)
			s.Put(k, n, []byte(n))
			want = append(want, recordPath(k, n))
		}
		wg.Add(1)
		go func(w int, s *Git) {
			defer wg.Done()
			errs[w] = s.Flush()
		}(w, s)
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", w, err)
		}
	}
	got := remoteFiles(t, remote)
	// Every live entry is there and no expired seed entry: each published
	// tree is built from the previous one, writers without expiry never add
	// the expired names back, and at least one writer with expiry published.
	if !reflect.DeepEqual(got, sorted(want)) {
		t.Fatalf("remote tree = %v\nwant %v", got, sorted(want))
	}
}

func TestGitExpirySHA256(t *testing.T) {
	isolateGit(t)
	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", "--object-format=sha256", remote).CombinedOutput(); err != nil {
		t.Skipf("git cannot create sha256 repositories here: %v\n%s", err, out)
	}
	clone := func() *Git {
		dir := t.TempDir()
		git(t, dir, "init", "-q", "--object-format=sha256")
		git(t, dir, "remote", "add", "origin", remote)
		g := NewGit(dir, "origin", DefaultGitRef)
		t.Cleanup(func() { g.Close() })
		return g
	}
	k := hexKey("k")
	s := clone()
	for _, n := range []string{"r1", "x1", "x2"} {
		s.Put(k, n, []byte(n))
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	a := clone()
	a.SetExpiry(expireX)
	a.Put(k, "r2", []byte("r2"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if f := git(t, remote, "rev-parse", "--show-object-format"); f != "sha256" {
		t.Fatalf("remote object format = %s", f)
	}
	want := []string{recordPath(k, "r1"), recordPath(k, "r2")}
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, want) {
		t.Fatalf("remote tree = %v\nwant %v", got, want)
	}
	checkMemoryMatchesRemote(t, a, remote, []string{k})
	b := clone()
	mustGet(t, b, k, "r1", []byte("r1"))
	mustGet(t, b, k, "r2", []byte("r2"))
}
