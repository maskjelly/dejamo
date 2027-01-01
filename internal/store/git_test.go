package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// isolateGit makes git ignore the developer's global and system configuration.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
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
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRemote creates an empty bare repository.
func newRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote.git")
	git(t, filepath.Dir(dir), "init", "--bare", "-q", dir)
	return dir
}

// newClone creates a working repository whose origin is remote.
func newClone(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "remote", "add", "origin", remote)
	return dir
}

func newGitStore(t *testing.T, remote string) *Git {
	t.Helper()
	g := NewGit(newClone(t, remote), "origin", DefaultGitRef)
	t.Cleanup(func() { g.Close() })
	return g
}

// remoteFiles lists the paths in the remote ref's tree.
func remoteFiles(t *testing.T, remote string) []string {
	t.Helper()
	out := git(t, remote, "ls-tree", "-r", "--name-only", DefaultGitRef)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func mustList(t *testing.T, s Store, key string) []string {
	t.Helper()
	ids, err := s.List(key)
	if err != nil {
		t.Fatalf("%s: List: %v", s.Name(), err)
	}
	return ids
}

func mustGet(t *testing.T, s Store, key, id string, want []byte) {
	t.Helper()
	got, err := s.Get(key, id)
	if err != nil {
		t.Fatalf("%s: Get %s/%s: %v", s.Name(), key[:8], id[:8], err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: Get %s/%s = %q, want %q", s.Name(), key[:8], id[:8], got, want)
	}
}

func sorted(s []string) []string {
	s = append([]string(nil), s...)
	sort.Strings(s)
	return s
}

func TestGitEmptyRemote(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	s := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	if ids := mustList(t, s, key); len(ids) != 0 {
		t.Fatalf("List = %v", ids)
	}
	if _, err := s.Get(key, id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get: err = %v, want ErrNotExist", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush with nothing pending: %v", err)
	}
	// Nothing pending must not contact the remote at all.
	missing := NewGit(newClone(t, filepath.Join(t.TempDir(), "does-not-exist.git")), "origin", DefaultGitRef)
	defer missing.Close()
	if err := missing.Flush(); err != nil {
		t.Fatalf("Flush with nothing pending on missing remote: %v", err)
	}
	// But reading from it reports the problem.
	if _, err := missing.List(key); err == nil {
		t.Fatalf("List on missing remote succeeded")
	}
}

func TestGitPutFlushVisibleInOtherClone(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	data := []byte("{\"record\":\"bytes\\n\"}\n\x00binary")
	if err := a.Put(key, id, data); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	b := newGitStore(t, remote)
	if ids := mustList(t, b, key); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("B List = %v", ids)
	}
	mustGet(t, b, key, id, data)
	// A still sees it after the flush.
	mustGet(t, a, key, id, data)
	if ids := mustList(t, a, key); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("A List after flush = %v", ids)
	}
}

func TestGitPendingVisibleLocallyOnly(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	if err := a.Put(key, id, []byte("pending")); err != nil {
		t.Fatal(err)
	}
	if ids := mustList(t, a, key); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("A List = %v", ids)
	}
	mustGet(t, a, key, id, []byte("pending"))

	b := newGitStore(t, remote)
	if ids := mustList(t, b, key); len(ids) != 0 {
		t.Fatalf("B sees unflushed record: %v", ids)
	}
	if _, err := b.Get(key, id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("B Get: %v", err)
	}
}

func TestGitPutTwiceBeforeFlushListsOnce(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	for i := 0; i < 3; i++ {
		if err := a.Put(key, id, []byte("same")); err != nil {
			t.Fatal(err)
		}
	}
	if ids := mustList(t, a, key); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("List after repeated Put = %v, want one id", ids)
	}
}

func TestGitNoHistory(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	s := newGitStore(t, remote)
	var want []string
	for round := 0; round < 3; round++ {
		for j := 0; j < 2; j++ {
			key, id := hexKey(fmt.Sprint("k", round, j)), hexKey(fmt.Sprint("i", round, j))
			if err := s.Put(key, id, []byte(id)); err != nil {
				t.Fatal(err)
			}
			want = append(want, recordPath(key, id))
		}
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
		if n := git(t, remote, "rev-list", "--count", DefaultGitRef); n != "1" {
			t.Fatalf("round %d: rev-list --count = %s, want 1", round, n)
		}
	}
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, sorted(want)) {
		t.Fatalf("remote tree = %v\nwant %v", got, sorted(want))
	}
	c := newGitStore(t, remote)
	for _, p := range want {
		parts := strings.Split(p, "/")
		id := strings.TrimSuffix(parts[3], ".json")
		mustGet(t, c, parts[2], id, []byte(id))
	}
}

func TestGitStaleView(t *testing.T) {
	for _, preexisting := range []bool{false, true} {
		t.Run(fmt.Sprintf("preexisting=%v", preexisting), func(t *testing.T) {
			isolateGit(t)
			remote := newRemote(t)
			var want []string
			if preexisting {
				z := newGitStore(t, remote)
				k, i := hexKey("zk"), hexKey("zi")
				z.Put(k, i, []byte("z"))
				if err := z.Flush(); err != nil {
					t.Fatal(err)
				}
				want = append(want, recordPath(k, i))
			}
			a, b := newGitStore(t, remote), newGitStore(t, remote)
			ka, ia := hexKey("ka"), hexKey("ia")
			kb, ib := hexKey("kb"), hexKey("ib")
			mustList(t, a, ka)
			mustList(t, b, kb)

			if err := a.Put(ka, ia, []byte("from a")); err != nil {
				t.Fatal(err)
			}
			if err := a.Flush(); err != nil {
				t.Fatal(err)
			}
			tipA := git(t, remote, "rev-parse", DefaultGitRef)
			if err := b.Put(kb, ib, []byte("from b")); err != nil {
				t.Fatal(err)
			}
			if err := b.Flush(); err != nil {
				t.Fatal(err)
			}
			if tipB := git(t, remote, "rev-parse", DefaultGitRef); tipB == tipA {
				t.Fatalf("B's flush did not move the ref")
			}
			want = append(want, recordPath(ka, ia), recordPath(kb, ib))
			if got := remoteFiles(t, remote); !reflect.DeepEqual(got, sorted(want)) {
				t.Fatalf("remote tree = %v\nwant %v", got, sorted(want))
			}
			c := newGitStore(t, remote)
			mustGet(t, c, ka, ia, []byte("from a"))
			mustGet(t, c, kb, ib, []byte("from b"))
			// B's own view now includes A's record too.
			mustGet(t, b, ka, ia, []byte("from a"))
		})
	}
}

func TestGitConcurrentFlush(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	const writers, perWriter = 8, 5
	stores := make([]*Git, writers)
	for w := range stores {
		stores[w] = newGitStore(t, remote)
	}
	type rec struct{ key, id, data string }
	var all []rec
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for w := range stores {
		var mine []rec
		for j := 0; j < perWriter; j++ {
			r := rec{hexKey(fmt.Sprint("key", w, j%2)), hexKey(fmt.Sprint("id", w, j)), fmt.Sprintf(`{"w":%d,"j":%d}`, w, j)}
			mine = append(mine, r)
		}
		all = append(all, mine...)
		wg.Add(1)
		go func(s *Git, mine []rec) {
			defer wg.Done()
			for _, r := range mine {
				if err := s.Put(r.key, r.id, []byte(r.data)); err != nil {
					errs[w] = err
					return
				}
			}
			errs[w] = s.Flush()
		}(stores[w], mine)
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", w, err)
		}
	}
	if n := git(t, remote, "rev-list", "--count", DefaultGitRef); n != "1" {
		t.Errorf("rev-list --count = %s", n)
	}
	if got := len(remoteFiles(t, remote)); got != writers*perWriter {
		t.Errorf("remote holds %d records, want %d", got, writers*perWriter)
	}
	c := newGitStore(t, remote)
	byKey := map[string][]string{}
	for _, r := range all {
		byKey[r.key] = append(byKey[r.key], r.id)
	}
	for key, ids := range byKey {
		if got := mustList(t, c, key); !reflect.DeepEqual(got, sorted(ids)) {
			t.Errorf("List %s = %v, want %v", key[:8], got, sorted(ids))
		}
	}
	for _, r := range all {
		mustGet(t, c, r.key, r.id, []byte(r.data))
	}
}

func TestGitSameKeySeveralIds(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key, other := hexKey("k"), hexKey("other")
	// Same first two characters would be ideal; at least make sure a key
	// sharing the r/<k2> directory is not mixed in.
	sibling := key[:2] + hexKey("sibling")[2:]
	ids := []string{hexKey("1"), hexKey("2"), hexKey("3")}
	for _, id := range ids {
		a.Put(key, id, []byte(id))
	}
	a.Put(other, hexKey("o"), []byte("o"))
	a.Put(sibling, hexKey("s"), []byte("s"))
	if got := mustList(t, a, key); !reflect.DeepEqual(got, sorted(ids)) {
		t.Fatalf("pending List = %v", got)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	b := newGitStore(t, remote)
	if got := mustList(t, b, key); !reflect.DeepEqual(got, sorted(ids)) {
		t.Fatalf("List = %v, want %v", got, sorted(ids))
	}
	if got := mustList(t, b, sibling); !reflect.DeepEqual(got, []string{hexKey("s")}) {
		t.Fatalf("sibling List = %v", got)
	}
}

func TestGitReputSameId(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	a.Put(key, id, []byte("same"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	a.Put(key, id, []byte("same"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	// From a second clone too, which has a fresh view.
	b := newGitStore(t, remote)
	b.Put(key, id, []byte("same"))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, []string{recordPath(key, id)}) {
		t.Fatalf("remote tree = %v", got)
	}
	for _, s := range []*Git{a, b, newGitStore(t, remote)} {
		if got := mustList(t, s, key); !reflect.DeepEqual(got, []string{id}) {
			t.Fatalf("%s List = %v", s.repo, got)
		}
		mustGet(t, s, key, id, []byte("same"))
	}
}

func TestGitRefDeletedAfterLoad(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	z := newGitStore(t, remote)
	z.Put(hexKey("zk"), hexKey("zi"), []byte("z"))
	if err := z.Flush(); err != nil {
		t.Fatal(err)
	}
	a := newGitStore(t, remote)
	key, id := hexKey("k"), hexKey("i")
	mustList(t, a, key) // load while the ref exists
	git(t, remote, "update-ref", "-d", DefaultGitRef)
	a.Put(key, id, []byte("a"))
	if err := a.Flush(); err != nil {
		t.Fatalf("Flush after ref deletion: %v", err)
	}
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, []string{recordPath(key, id)}) {
		t.Fatalf("remote tree = %v (deleted records must stay deleted)", got)
	}
	mustGet(t, newGitStore(t, remote), key, id, []byte("a"))
}

// A push whose lease is stale must be rejected: simulate a writer that
// loaded an old tip, without the retry loop hiding the outcome.
func TestGitLeaseRejectsStalePush(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a, b := newGitStore(t, remote), newGitStore(t, remote)
	mustList(t, a, hexKey("x"))
	mustList(t, b, hexKey("x"))
	a.Put(hexKey("ka"), hexKey("ia"), []byte("a"))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	// B still believes the ref does not exist.
	b.mu.Lock()
	b.pending[recordPath(hexKey("kb"), hexKey("ib"))] = []byte("b")
	commit, err := b.buildCommit()
	b.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "push", "--quiet", "--force-with-lease="+DefaultGitRef+":", "origin", commit.id+":"+DefaultGitRef)
	cmd.Dir = b.repo
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("push with stale (absent) lease succeeded: %s", out)
	}
	if !isLeaseRace(fmt.Errorf("%s", out)) {
		t.Fatalf("rejection not recognised as a race: %s", out)
	}
	if got := remoteFiles(t, remote); !reflect.DeepEqual(got, []string{recordPath(hexKey("ka"), hexKey("ia"))}) {
		t.Fatalf("remote tree changed: %v", got)
	}
}

func TestGitName(t *testing.T) {
	g := NewGit("/repo", "origin", "refs/x/y")
	if n := g.Name(); !strings.Contains(n, "origin") || !strings.Contains(n, "refs/x/y") {
		t.Fatalf("Name = %q", n)
	}
}
