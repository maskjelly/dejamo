package view_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/view"
)

// The tests in this file play a task that tries to rearrange its view after
// reading or listing, so that Probe finds untouched copies where the things
// it read were. Probe must count what it cannot prove untouched as read or
// listed.

// tamperScope is a small repository whose whole tree is the scope. Under
// fixtures/src lies a copy of src that a task can move into src's place.
func tamperScope(t *testing.T) *snapshot.Scoped {
	t.Helper()
	isolateGit(t)
	root := filepath.Join(resolvedTempDir(t), "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, root, "git", "init", "-q")
	for _, p := range []string{
		"src/a.txt", "src/b.txt", "src/sub/c.txt",
		"fixtures/src/a.txt", "fixtures/src/b.txt", "fixtures/src/sub/c.txt",
		"plugins/one.txt", "plugins/two.txt",
		"top.txt",
	} {
		put(t, root, p, []byte(p+"\n"), 0o644)
	}
	snap, err := snapshot.FromWorktree(root, filepath.Join(t.TempDir(), "base"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return snap.Scope(glob.MustCompile([]string{"**"}))
}

func materialize(t *testing.T, sc *snapshot.Scoped) *view.View {
	t.Helper()
	v, err := view.Materialize(sc, filepath.Join(resolvedTempDir(t), "view"))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func mustReadFile(t *testing.T, p string) {
	t.Helper()
	if _, err := os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
}

func mustReadDir(t *testing.T, p string) {
	t.Helper()
	if _, err := os.ReadDir(p); err != nil {
		t.Fatal(err)
	}
}

func wantRead(t *testing.T, u view.Usage, rels ...string) {
	t.Helper()
	for _, r := range rels {
		if !slices.Contains(u.Read, r) {
			t.Errorf("%s not reported read; read=%q listed=%q", r, u.Read, u.Listed)
		}
	}
}

func wantListed(t *testing.T, u view.Usage, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if !slices.Contains(u.Listed, d) {
			t.Errorf("%q not reported listed; read=%q listed=%q", d, u.Read, u.Listed)
		}
	}
}

// 1. Read src/a.txt, rename src away and the untouched copy in. Renaming a
// directory moves neither the access time nor the change time of the files
// inside it, so only the identity check shows the swap.
func TestTamperDirectorySwap(t *testing.T) {
	v := materialize(t, tamperScope(t))
	mustReadFile(t, vp(v, "src/a.txt"))
	mustRename(t, vp(v, "src"), vp(v, ".seen"))
	mustRename(t, vp(v, "fixtures/src"), vp(v, "src"))
	u := probe(t, v)
	t.Logf("read=%q listed=%q", u.Read, u.Listed)
	wantRead(t, u, "src/a.txt")
	wantListed(t, u, "src")
}

// 2. The same with a symlink in place of src, aimed at the untouched copy or
// at the renamed original.
func TestTamperSymlinkSwap(t *testing.T) {
	for _, c := range []struct{ name, target string }{
		{"to the untouched copy", "fixtures/src"},
		{"to the renamed original", ".seen"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := materialize(t, tamperScope(t))
			mustReadFile(t, vp(v, "src/a.txt"))
			mustRename(t, vp(v, "src"), vp(v, ".seen"))
			if err := os.Symlink(c.target, vp(v, "src")); err != nil {
				t.Fatal(err)
			}
			u := probe(t, v)
			t.Logf("read=%q listed=%q", u.Read, u.Listed)
			wantRead(t, u, "src/a.txt")
			wantListed(t, u, "src")
		})
	}
}

// 3. List plugins/, then put the directory's access time back to the
// sentinel. Setting a timestamp moves the change time.
func TestTamperDirectoryAtimeReset(t *testing.T) {
	sc := tamperScope(t)
	for _, c := range []struct {
		name  string
		reset func(t *testing.T, p string)
	}{
		{"fsx.MarkUnread", func(t *testing.T, p string) {
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := fsx.MarkUnread(p, fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"os.Chtimes", func(t *testing.T, p string) {
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, fsx.Sentinel, fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := materialize(t, sc)
			p := vp(v, "plugins")
			mustReadDir(t, p)
			c.reset(t, p)
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if fsx.WasAccessed(fi) {
				t.Fatalf("access time not put back: %v", fsx.Atime(fi))
			}
			u := probe(t, v)
			t.Logf("read=%q listed=%q", u.Read, u.Listed)
			if !slices.Equal(u.Listed, []string{"plugins"}) || len(u.Read) != 0 {
				t.Errorf("read=%q listed=%q, want only plugins listed", u.Read, u.Listed)
			}
		})
	}
}

// The attack as first shown, with touch -a. On Linux every timestamp change
// moves ctime. On APFS setting only the access time does not, so there the
// listing stays unseen; the test records that gap.
func TestTamperDirectoryTouchA(t *testing.T) {
	v := materialize(t, tamperScope(t))
	p := vp(v, "plugins")
	mustReadDir(t, p)
	cmd := exec.Command("touch", "-a", "-t", "200001010000", p)
	cmd.Env = append(os.Environ(), "TZ=UTC")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("touch: %v %s", err, out)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fsx.WasAccessed(fi) {
		t.Fatalf("access time not put back: %v", fsx.Atime(fi))
	}
	u := probe(t, v)
	listed := slices.Contains(u.Listed, "plugins")
	t.Logf("%s: listing then touch -a -> plugins listed=%v (listed=%q)", runtime.GOOS, listed, u.Listed)
	if runtime.GOOS == "darwin" {
		if listed {
			t.Errorf("KNOWN GAP closed? touch -a on a directory is now seen on APFS")
		}
		return
	}
	if !listed {
		t.Errorf("plugins not listed after a listing and touch -a")
	}
}

// 4. Read src/a.txt, then rename the untouched copy over it.
func TestTamperFileReplacedByRename(t *testing.T) {
	v := materialize(t, tamperScope(t))
	mustReadFile(t, vp(v, "src/a.txt"))
	mustRename(t, vp(v, "fixtures/src/a.txt"), vp(v, "src/a.txt"))
	fi, err := os.Lstat(vp(v, "src/a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fsx.WasAccessed(fi) {
		t.Fatal("the copy moved into place looks read already; the test proves nothing")
	}
	u := probe(t, v)
	t.Logf("read=%q listed=%q", u.Read, u.Listed)
	wantRead(t, u, "src/a.txt")
}

// 5. Read a file and put its access time back.
func TestTamperFileAtimeReset(t *testing.T) {
	v := materialize(t, tamperScope(t))
	p := vp(v, "src/a.txt")
	mustReadFile(t, p)
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.MarkUnread(p, fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	u := probe(t, v)
	t.Logf("read=%q listed=%q", u.Read, u.Listed)
	if !slices.Equal(u.Read, []string{"src/a.txt"}) || len(u.Listed) != 0 {
		t.Errorf("read=%q listed=%q, want only src/a.txt read", u.Read, u.Listed)
	}
}

func wantNothing(t *testing.T, what string, v *view.View) {
	t.Helper()
	u := probe(t, v)
	if len(u.Read) != 0 || len(u.Listed) != 0 {
		t.Errorf("%s: untouched view reports read=%q listed=%q", what, u.Read, u.Listed)
	}
}

// 6. Views nobody touched report nothing, also after directories that are
// not part of the scope were added and the view sealed again.
func TestUntouchedViewReportsNothing(t *testing.T) {
	sc := tamperScope(t)

	t.Run("Materialize", func(t *testing.T) {
		wantNothing(t, "Materialize", materialize(t, sc))
	})

	t.Run("Clone", func(t *testing.T) {
		proto := materialize(t, sc)
		c, err := proto.Clone(filepath.Join(resolvedTempDir(t), "clone"), nil)
		if errors.Is(err, fsx.ErrNoTreeClone) {
			t.Skip("no tree clones on this file system")
		}
		if err != nil {
			t.Fatal(err)
		}
		wantNothing(t, "Clone", c)
		mustReadFile(t, vp(c, "src/a.txt"))
		if u := probe(t, c); !slices.Equal(u.Read, []string{"src/a.txt"}) {
			t.Errorf("read in the clone: got %q", u.Read)
		}
	})

	t.Run("Seal after adding mount points", func(t *testing.T) {
		v := materialize(t, sc)
		for _, d := range []string{"node_modules", "src/node_modules/.bin"} {
			if err := os.MkdirAll(vp(v, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// Without sealing again, the directories that got entries count as
		// listed.
		u := probe(t, v)
		if !slices.Equal(u.Listed, []string{"", "src"}) || len(u.Read) != 0 {
			t.Errorf("before the second Seal: read=%q listed=%q, want root and src listed", u.Read, u.Listed)
		}
		if err := v.Seal(); err != nil {
			t.Fatal(err)
		}
		wantNothing(t, "second Seal", v)
		if err := v.Seal(); err != nil {
			t.Fatal(err)
		}
		wantNothing(t, "third Seal", v)
		// The view still sees what a task does afterwards.
		mustReadFile(t, vp(v, "src/b.txt"))
		mustReadDir(t, vp(v, "plugins"))
		u = probe(t, v)
		if !slices.Equal(u.Read, []string{"src/b.txt"}) || !slices.Equal(u.Listed, []string{"plugins"}) {
			t.Errorf("after reading: read=%q listed=%q", u.Read, u.Listed)
		}
	})
}

// 7. A directory the task made unreadable: Probe does not fail, the directory
// counts as listed and the files below it as read.
func TestTamperUnreadableDirectory(t *testing.T) {
	v := materialize(t, tamperScope(t))
	d := vp(v, "src/sub")
	if err := os.Chmod(d, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d, 0o755) })
	u, err := v.Probe()
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	t.Logf("read=%q listed=%q", u.Read, u.Listed)
	wantListed(t, u, "src/sub")
	if _, err := os.Lstat(vp(v, "src/sub/c.txt")); err == nil {
		// Running as root: permissions do not stop the look, and the file
		// really is untouched.
		t.Logf("src/sub/c.txt is still reachable (running as root?)")
		return
	}
	if !slices.Equal(u.Read, []string{"src/sub/c.txt"}) {
		t.Errorf("read %q, want src/sub/c.txt", u.Read)
	}
}

// 8. Creating a file lists the directory that holds it and reads nothing.
func TestTamperNewFileListsOnlyItsDirectory(t *testing.T) {
	v := materialize(t, tamperScope(t))
	if err := os.WriteFile(vp(v, "src/new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	u := probe(t, v)
	if len(u.Read) != 0 || !slices.Equal(u.Listed, []string{"src"}) {
		t.Errorf("read=%q listed=%q, want only src listed", u.Read, u.Listed)
	}
}

// 9. Reads through other routes to the same file.
func TestTamperReadByOtherRoute(t *testing.T) {
	sc := tamperScope(t)
	t.Run("hard link outside the view", func(t *testing.T) {
		v := materialize(t, sc)
		hl := filepath.Join(filepath.Dir(v.Dir), "hl")
		if err := os.Link(vp(v, "src/a.txt"), hl); err != nil {
			t.Fatal(err)
		}
		mustReadFile(t, hl)
		fi, err := os.Lstat(hl)
		if err != nil {
			t.Fatal(err)
		}
		if err := fsx.MarkUnread(hl, fi.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(hl); err != nil {
			t.Fatal(err)
		}
		u := probe(t, v)
		t.Logf("read=%q listed=%q", u.Read, u.Listed)
		if !slices.Equal(u.Read, []string{"src/a.txt"}) {
			t.Errorf("read %q, want src/a.txt", u.Read)
		}
	})
	t.Run("hard link in the view", func(t *testing.T) {
		v := materialize(t, sc)
		hl := vp(v, "src/hl")
		if err := os.Link(vp(v, "src/a.txt"), hl); err != nil {
			t.Fatal(err)
		}
		mustReadFile(t, hl)
		u := probe(t, v)
		t.Logf("read=%q listed=%q", u.Read, u.Listed)
		wantRead(t, u, "src/a.txt")
	})
	t.Run("renamed parent, renamed back", func(t *testing.T) {
		v := materialize(t, sc)
		mustRename(t, vp(v, "src"), vp(v, "elsewhere"))
		mustReadFile(t, vp(v, "elsewhere/a.txt"))
		mustRename(t, vp(v, "elsewhere"), vp(v, "src"))
		u := probe(t, v)
		t.Logf("read=%q listed=%q", u.Read, u.Listed)
		if !slices.Equal(u.Read, []string{"src/a.txt"}) {
			t.Errorf("read %q, want src/a.txt", u.Read)
		}
	})
	t.Run("renamed parent, access time put back, renamed back", func(t *testing.T) {
		v := materialize(t, sc)
		mustRename(t, vp(v, "src"), vp(v, "elsewhere"))
		p := vp(v, "elsewhere/a.txt")
		mustReadFile(t, p)
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := fsx.MarkUnread(p, fi.ModTime()); err != nil {
			t.Fatal(err)
		}
		mustRename(t, vp(v, "elsewhere"), vp(v, "src"))
		u := probe(t, v)
		t.Logf("read=%q listed=%q", u.Read, u.Listed)
		wantRead(t, u, "src/a.txt")
	})
}
