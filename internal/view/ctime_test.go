package view_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/view"
)

// A read stays visible when the reader puts the access time back: doing so
// moves the file's ctime past the view's mark.
func TestRestoredAccessTimeStillRead(t *testing.T) {
	f := newFixture(t)
	a := []string{"src/a.txt"}
	restore := func(t *testing.T, v *view.View, how func(p string)) {
		t.Helper()
		p := vp(v, "src/a.txt")
		if _, err := os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
		how(p)
		// The access time really is the sentinel again, so only the ctime
		// rule can see the read.
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fsx.WasAccessed(fi) {
			t.Fatalf("access time not restored: %v", fsx.Atime(fi))
		}
	}
	runScenarios(t, f, []scenario{
		{"os.Chtimes back to the sentinel", func(t *testing.T, v *view.View) {
			restore(t, v, func(p string) {
				fi, _ := os.Lstat(p)
				if err := os.Chtimes(p, fsx.Sentinel, fi.ModTime()); err != nil {
					t.Fatal(err)
				}
			})
		}, a, none},
		{"MarkUnread after reading", func(t *testing.T, v *view.View) {
			restore(t, v, func(p string) {
				fi, _ := os.Lstat(p)
				if err := fsx.MarkUnread(p, fi.ModTime()); err != nil {
					t.Fatal(err)
				}
			})
		}, a, none},
		{"chmod", func(t *testing.T, v *view.View) {
			if err := os.Chmod(vp(v, "src/a.txt"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, a, none},
		{"chmod to the same mode", func(t *testing.T, v *view.View) {
			if err := os.Chmod(vp(v, "src/a.txt"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, a, none},
		// Changing a directory's entries moves its ctime, so the directory
		// counts as listed: an over-report Probe accepts so that a listing
		// followed by stamping the access time back stays visible.
		{"create a file in a directory", func(t *testing.T, v *view.View) {
			if err := os.WriteFile(vp(v, "src/sub/new.txt"), []byte("n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(vp(v, "src/newdir"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, none, []string{"src", "src/sub"}},
		{"delete another file of the directory", func(t *testing.T, v *view.View) {
			if err := os.Remove(vp(v, "src/sub/d.txt")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/sub/d.txt"}, []string{"src/sub"}},
	})
}

// restoreAtimeOnly reads src/a.txt and then puts back only its access time,
// the way touch -a and GNU tar --atime-preserve do: utimensat with the
// modification time omitted.
func restoreAtimeOnly(t *testing.T, v *view.View, tool bool) {
	t.Helper()
	p := vp(v, "src/a.txt")
	if _, err := os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	if tool {
		cmd := exec.Command("touch", "-a", "-t", "200001010000", p)
		cmd.Env = append(os.Environ(), "TZ=UTC")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("touch: %v %s", err, out)
		}
	} else {
		ts := []unix.Timespec{unix.NsecToTimespec(fsx.Sentinel.UnixNano()), {Nsec: utimeOmit}}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, 0); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fsx.WasAccessed(fi) {
		t.Fatalf("access time not restored: %v", fsx.Atime(fi))
	}
}

func TestAtimeOnlyRestoreStillRead(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("APFS does not move ctime when only the access time is set: see TestKnownGapAtimeOnlyRestoreOnAPFS")
	}
	f := newFixture(t)
	a := []string{"src/a.txt"}
	runScenarios(t, f, []scenario{
		{"touch -a -t 200001010000", func(t *testing.T, v *view.View) { restoreAtimeOnly(t, v, true) }, a, none},
		{"utimensat atime only", func(t *testing.T, v *view.View) { restoreAtimeOnly(t, v, false) }, a, none},
	})
}

// On APFS, setting only the access time (utimensat with UTIME_OMIT for the
// modification time, as touch -a does) leaves ctime unchanged, and no other
// attribute visible without privileges records it. A read followed by such a
// restore goes unseen. This test records the gap; when it starts failing the
// gap has been closed.
func TestKnownGapAtimeOnlyRestoreOnAPFS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS behaviour; Linux moves ctime on every timestamp change")
	}
	f := newFixture(t)
	for _, tool := range []bool{true, false} {
		v := f.view(t)
		restoreAtimeOnly(t, v, tool)
		r := f.fileReads(probe(t, v))
		t.Logf("KNOWN GAP check (touch=%v): read of src/a.txt, then atime-only restore -> Probe reads %q", tool, r)
		if len(r) != 0 {
			t.Errorf("gap closed? the read is now detected: %q", r)
		}
	}
}

// smallSnapshot builds a few files in a few directories.
func smallSnapshot(t *testing.T) *snapshot.Snapshot {
	t.Helper()
	isolateGit(t)
	root := filepath.Join(resolvedTempDir(t), "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, root, "git", "init", "-q")
	for _, p := range []string{"a", "b", "d/c", "d/e", "d/f/g", "d/f/h", "x/y"} {
		put(t, root, p, []byte(p+"\n"), 0o644)
	}
	put(t, root, "run.sh", []byte("#!/bin/sh\n"), 0o755)
	snap, err := snapshot.FromWorktree(root, filepath.Join(t.TempDir(), "base"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// Probing right after materializing finds nothing: the mark separates the
// view's own stamps from later changes even on a coarse ctime clock.
func TestNoFalseReadsRightAfterMaterialize(t *testing.T) {
	snap := smallSnapshot(t)
	sc := snap.Scope(glob.MustCompile([]string{"**"}))
	parent := resolvedTempDir(t)
	const rounds = 300
	falsePositives := 0
	var total, worst time.Duration
	for i := 0; i < rounds; i++ {
		dir := filepath.Join(parent, "v")
		start := time.Now()
		v, err := view.Materialize(sc, dir)
		d := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		total += d
		if d > worst {
			worst = d
		}
		u := probe(t, v)
		if len(u.Read) != 0 || len(u.Listed) != 0 {
			falsePositives++
			t.Errorf("round %d: untouched view reports read=%q listed=%q", i, u.Read, u.Listed)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d rounds, %d false positives; Materialize of %d files: mean %v, worst %v", rounds, falsePositives, len(sc.Paths()), total/rounds, worst)
	// No marker files are left behind.
	entries, _ := os.ReadDir(parent)
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("left in the parent directory: %q", names)
	}
}

// A change made at once after Materialize returns is seen, however coarse
// the ctime clock.
func TestChangeRightAfterMaterializeIsSeen(t *testing.T) {
	snap := smallSnapshot(t)
	sc := snap.Scope(glob.MustCompile([]string{"**"}))
	parent := resolvedTempDir(t)
	for i := 0; i < 100; i++ {
		dir := filepath.Join(parent, "v")
		v, err := view.Materialize(sc, dir)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "d", "c")
		if _, err := os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
		fi, _ := os.Lstat(p)
		if err := os.Chtimes(p, fsx.Sentinel, fi.ModTime()); err != nil {
			t.Fatal(err)
		}
		u := probe(t, v)
		if !eq(u.Read, []string{"d/c"}) {
			t.Fatalf("round %d: read %q, want d/c", i, u.Read)
		}
		os.RemoveAll(dir)
	}
}
