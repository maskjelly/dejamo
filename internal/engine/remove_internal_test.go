package engine

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// goneTree makes a directory tree with more entries than one batch, and
// returns it with a file outside it that a symbolic link inside points at.
func goneTree(t *testing.T) (dir, outside string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "r-1.gone")
	outsideDir := filepath.Join(root, "outside")
	outside = filepath.Join(outsideDir, "kept.txt")
	for _, d := range []string{filepath.Join(dir, "a", "b"), outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3*removeBatch; i++ {
		if err := os.WriteFile(filepath.Join(dir, "a", "f"+strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideDir, filepath.Join(dir, "a", "b", "link")); err != nil {
		t.Fatal(err)
	}
	return dir, outside
}

func TestRemoveWhenIdleWaitsForRunsAndThenRemoves(t *testing.T) {
	dir, outside := goneTree(t)
	lockPath := filepath.Join(t.TempDir(), "busy")
	run, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	if err := syscall.Flock(int(run.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- RemoveWhenIdle(lockPath, dir) }()
	select {
	case err := <-done:
		t.Fatalf("removal finished while a run held the lock (error: %v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "a")); err != nil || len(entries) != 3*removeBatch+1 {
		t.Fatalf("entries were removed while a run held the lock: %d left, error %v", len(entries), err)
	}
	if err := syscall.Flock(int(run.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("removal did not finish after the run released the lock")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the directory is still there: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("a file behind a symbolic link was removed: %v", err)
	}
}

func TestRemoveWhenIdleRemovesWhatATaskMadeUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permissions do not stop root")
	}
	dir, _ := goneTree(t)
	if err := os.Chmod(filepath.Join(dir, "a"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "a"), 0o755) })
	if err := RemoveWhenIdle(filepath.Join(t.TempDir(), "busy"), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the directory is still there: %v", err)
	}
}

// Somebody removing a dejamo home must not find a file appear in it.
func TestRemoveWhenIdleDoesNotCreateTheLockFile(t *testing.T) {
	dir, _ := goneTree(t)
	lockPath := filepath.Join(t.TempDir(), "busy")
	if err := RemoveWhenIdle(lockPath, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("the lock file was created: %v", err)
	}
}

func TestRemoveWhenIdleRefusesOtherDirectories(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "important")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveWhenIdle(filepath.Join(t.TempDir(), "busy"), dir); err == nil {
		t.Fatal("a directory that is not marked as gone was accepted")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the directory was removed: %v", err)
	}
}

func TestBusyHoldsTheLockRemovalLooksAt(t *testing.T) {
	t.Setenv("DEJAMO_HOME", t.TempDir())
	release := busy()
	probe, err := os.OpenFile(busyPath(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("the lock was free while a run was marked busy")
	}
	release()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the lock was still held after the run ended: %v", err)
	}
}
