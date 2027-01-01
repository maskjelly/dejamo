package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// oldEnv makes an environment directory under envs that was last used
// twenty days ago.
func oldEnv(t *testing.T, envs, id string) string {
	t.Helper()
	dir := filepath.Join(envs, id)
	if err := os.MkdirAll(filepath.Join(dir, "v"), 0o755); err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(dir, "ok")
	if err := os.WriteFile(ok, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-20 * 24 * time.Hour)
	if err := os.Chtimes(ok, then, then); err != nil {
		t.Fatal(err)
	}
	return dir
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// A run that holds an environment's lock is building it or, at a shared
// stage, working with it. The sweep leaves such an environment alone however
// old its marker is, and takes it once the lock is free.
func TestSweepLeavesALockedEnvironment(t *testing.T) {
	envs := t.TempDir()
	dir := oldEnv(t, envs, "aaaa")
	lock, err := lockFile(dir+".lock", true)
	if err != nil {
		t.Fatal(err)
	}
	sweepEnvs(envs, "other")
	if !exists(dir) || !exists(dir+".lock") {
		t.Fatalf("an environment whose lock is held was swept")
	}
	lock.Close()
	sweepEnvs(envs, "other")
	if exists(dir) || exists(dir+".lock") {
		t.Fatalf("an unused environment survived the sweep: dir %v, lock %v", exists(dir), exists(dir+".lock"))
	}
}

// The environment a run is about to build is never swept, and neither is one
// that was used in the meantime.
func TestSweepKeepsTheCurrentAndTheRecentlyUsed(t *testing.T) {
	envs := t.TempDir()
	current := oldEnv(t, envs, "aaaa")
	recent := oldEnv(t, envs, "bbbb")
	now := time.Now()
	if err := os.Chtimes(filepath.Join(recent, "ok"), now, now); err != nil {
		t.Fatal(err)
	}
	sweepEnvs(envs, "aaaa")
	if !exists(current) || !exists(recent) {
		t.Fatalf("swept: current %v, recent %v", !exists(current), !exists(recent))
	}
}

// A removal that was cut short leaves a renamed tree behind. A later sweep
// finishes the job, but not while the removal may still be running.
func TestSweepFinishesInterruptedRemovals(t *testing.T) {
	envs := t.TempDir()
	stale := filepath.Join(envs, "aaaa.gone")
	fresh := filepath.Join(envs, "bbbb.gone")
	for _, d := range []string{stale, fresh} {
		if err := os.MkdirAll(filepath.Join(d, "v"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	then := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, then, then); err != nil {
		t.Fatal(err)
	}
	sweepEnvs(envs, "other")
	for deadline := time.Now().Add(10 * time.Second); exists(stale); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("what an interrupted removal left behind is still there")
		}
	}
	if !exists(fresh) {
		t.Fatal("a removal that may still be running was interfered with")
	}
}

// A lock file can be removed, with its environment, while a process waits
// for it. That process must not end up with a lock on the removed file: the
// next one would lock the new file at the same path, and both would build.
func TestLockIsTakenOnTheFileAtThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	first, err := lockFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *os.File, 1)
	go func() {
		f, err := lockFile(path, true)
		if err != nil {
			t.Error(err)
		}
		got <- f
	}()
	select {
	case <-got:
		t.Fatal("a second lock was given while the first was held")
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := lockFile(path, false); err == nil {
		t.Fatal("a held lock was given without waiting")
	}
	// What the sweep does: remove the file, then let go.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	first.Close()
	var second *os.File
	select {
	case second = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting process never got the lock")
	}
	if second == nil {
		t.FailNow()
	}
	defer second.Close()
	held, err := second.Stat()
	if err != nil {
		t.Fatal(err)
	}
	now, err := os.Stat(path)
	if err != nil {
		t.Fatalf("the lock that was given is on a file that is gone: %v", err)
	}
	if !os.SameFile(held, now) {
		t.Fatal("the lock that was given is not on the file at the path")
	}
	if _, err := lockFile(path, false); err == nil {
		t.Fatal("the lock at the path is free although a process believes it holds it")
	}
}
