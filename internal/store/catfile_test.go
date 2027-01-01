package store

import (
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// catPid returns the pid of the running reader, or 0.
func catPid(g *Git) int {
	g.cat.mu.Lock()
	defer g.cat.mu.Unlock()
	if g.cat.cmd == nil {
		return 0
	}
	return g.cat.cmd.Process.Pid
}

// publish writes n entries under key through a fresh store.
func publish(t *testing.T, remote, key, prefix string, n int) []string {
	t.Helper()
	s := newGitStore(t, remote)
	var names []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("%s%d", prefix, i)
		s.Put(key, name, []byte(name))
		names = append(names, name)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestGitBatchReadsAfterFetchAndFlush(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k := hexKey("k")
	publish(t, remote, k, "a", 1)
	g := newGitStore(t, remote)
	mustGet(t, g, k, "a0", []byte("a0"))
	pid := catPid(g)
	if pid == 0 {
		t.Fatal("no reader running after Get")
	}

	// More than fetch.unpackLimit objects arrive as a new pack; a few arrive
	// as loose objects. Both must be readable through the running reader.
	for _, c := range []struct {
		prefix string
		n      int
	}{{"b", 150}, {"c", 3}} {
		names := publish(t, remote, k, c.prefix, c.n)
		g.mu.Lock()
		err := g.fetch()
		g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			mustGet(t, g, k, n, []byte(n))
		}
	}
	// Flush: another writer moved the ref, so this goes through a refetch,
	// then the entries just published are read from the new tree.
	publish(t, remote, k, "d", 2)
	g.Put(k, "e0", []byte("e0"))
	if err := g.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a0", "b149", "c2", "d1", "e0"} {
		mustGet(t, g, k, n, []byte(n))
	}
	if now := catPid(g); now != pid {
		t.Logf("reader was restarted (pid %d -> %d)", pid, now)
	} else {
		t.Logf("same reader process (pid %d) served every read", pid)
	}
}

func TestGitBatchSurvivesKill(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k := hexKey("k")
	publish(t, remote, k, "a", 2)
	g := newGitStore(t, remote)
	mustGet(t, g, k, "a0", []byte("a0"))
	pid := catPid(g)
	g.cat.mu.Lock()
	err := g.cat.cmd.Process.Kill()
	g.cat.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	mustGet(t, g, k, "a1", []byte("a1"))
	if now := catPid(g); now == 0 || now == pid {
		t.Fatalf("reader not restarted: pid %d -> %d", pid, now)
	}
	// Killing it with its stdin closed under it is handled too.
	g.cat.mu.Lock()
	g.cat.in.Close()
	g.cat.mu.Unlock()
	mustGet(t, g, k, "a0", []byte("a0"))
}

func TestGitBatchClose(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k := hexKey("k")
	publish(t, remote, k, "a", 1)
	g := newGitStore(t, remote)
	mustGet(t, g, k, "a0", []byte("a0"))
	pid := catPid(g)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if catPid(g) != 0 {
		t.Fatal("reader still set after Close")
	}
	// The process is gone (and reaped).
	if p, err := os.FindProcess(pid); err == nil {
		if err := p.Signal(syscall.Signal(0)); err == nil {
			t.Fatalf("reader pid %d still alive after Close", pid)
		}
	}
	g.Close() // twice is fine
	// Usable after Close.
	mustGet(t, g, k, "a0", []byte("a0"))
	g.Close()
}

func TestGitConcurrentGet(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	k := hexKey("k")
	names := publish(t, remote, k, "a", 40)
	g := newGitStore(t, remote)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i, n := range names {
				b, err := g.Get(k, n)
				if err != nil || string(b) != n {
					t.Errorf("Get %s = %q, %v", n, b, err)
					return
				}
				if i%10 == 0 {
					g.Put(k, fmt.Sprintf("p%d%d", w, i), []byte("p"))
					g.List(k)
				}
			}
		}(w)
	}
	wg.Wait()
}

// TestGitGet500Timing measures 500 Get calls on a store holding 500 entries.
func TestGitGet500Timing(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	isolateGit(t)
	remote := newRemote(t)
	w := newGitStore(t, remote)
	type kn struct{ key, name string }
	var all []kn
	for i := 0; i < 500; i++ {
		e := kn{hexKey(fmt.Sprint("tk", i%50)), "r" + hexKey(fmt.Sprint("tn", i))}
		all = append(all, e)
		if err := w.Put(e.key, e.name, []byte(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	r := newGitStore(t, remote)
	mustList(t, r, all[0].key) // load outside the timed part
	start := time.Now()
	for i, e := range all {
		mustGet(t, r, e.key, e.name, []byte(fmt.Sprintf(`{"i":%d}`, i)))
	}
	t.Logf("500 Get calls on 500 entries: %v", time.Since(start))
}
