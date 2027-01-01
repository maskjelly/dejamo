// Package view builds the private directory a task runs in and afterwards
// reads back which of its files the task touched.
//
// A view holds exactly the files of the task's scope, cloned from the frozen
// snapshot. Nothing else of the repository exists in it, so a task cannot
// depend on a file that its key does not account for: such a read fails.
// Every file and every directory starts with a sentinel access time; reading
// a file or listing a directory moves it.
//
// The task can write to its view, so what is found there afterwards may have
// been arranged by the task. Probe therefore counts a file as unread, or a
// directory as unlisted, only when it can prove it, and counts everything
// else as read or listed. The proof is:
//
//   - The path still leads to the very file or directory the view put there
//     (same device and inode number). Otherwise the task may have read the
//     original and then moved an untouched copy into its place, for example
//     by renaming a directory away and another one in, or by putting a
//     symlink where a directory was. Renaming a directory changes neither
//     the access time nor the change time of the files inside it, so only
//     the identity shows the swap.
//   - Its access time is still the sentinel.
//   - Its status change time (ctime) is not later than the view's mark.
//     Some tools put an access time back after reading (tar
//     --atime-preserve, backup and sync tools, touch -a). On Linux setting
//     any timestamp moves ctime, which no program can set to a chosen value,
//     so a read followed by such a restore is still seen. The same holds for
//     a directory listed and then stamped back. The rule also means that
//     creating, renaming or removing an entry of a scope directory counts as
//     listing it: that over-reports, which is safe.
//   - Its path can be examined at all. A path that was removed, made
//     unreadable or turned into something else counts as read or listed.
//
// On APFS, setting only the access time (touch -a) does not move ctime, so
// there a read or listing followed by such a restore goes unseen; see
// TestKnownGapAtimeOnlyRestoreOnAPFS.
package view

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
	"github.com/maskjelly/dejamo/internal/snapshot"
)

// View is a materialized scope.
type View struct {
	Dir   string // root of the copy of the repository
	scope *snapshot.Scoped
	paths []string // the scope's files, in the order of fileIDs
	// fileIDs[i] is the identity of the file placed at paths[i]; zero for
	// symlinks and where it is not known (a prototype copied in one call).
	fileIDs []fsx.ID
	dirs    []string // repo-relative directories created for scope files, "" included
	dirIDs  []fsx.ID // identity of each of dirs, taken by Seal
	// mark is a ctime no later than that of any file or directory of the
	// view as sealed and earlier than any change made after Seal returned.
	mark time.Time
}

// Materialize clones the scope into dir, which must not exist yet.
func Materialize(sc *snapshot.Scoped, dir string) (*View, error) {
	if sc.Snap.Dir == "" {
		return nil, fmt.Errorf("snapshot of %s has no files to run on", sc.Snap.Source)
	}
	paths := sc.Paths()
	v := &View{Dir: dir, scope: sc, paths: paths, fileIDs: make([]fsx.ID, len(paths)), dirs: sc.Dirs()}
	for _, d := range v.dirs {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755); err != nil {
			return nil, err
		}
	}
	errs := make([]error, len(paths))
	each(len(paths), func(i int) { v.fileIDs[i], errs[i] = v.place(paths[i]) })
	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("view %s: %w", paths[i], err)
		}
	}
	if err := v.Seal(); err != nil {
		return nil, err
	}
	return v, nil
}

// Prototype makes a view that exists only to be copied with Clone. When the
// scope is the whole snapshot and the file system can copy a tree in one
// call, the snapshot's own directory is copied; otherwise the prototype is
// built like any view.
func Prototype(sc *snapshot.Scoped, dir string) (*View, error) {
	if sc.Snap.Dir != "" && len(sc.Paths()) == sc.Snap.Len() {
		if err := fsx.CloneTree(sc.Snap.Dir, dir); err == nil {
			// No identities: a prototype is only copied, never probed.
			return &View{Dir: dir, scope: sc, paths: sc.Paths(), dirs: sc.Dirs()}, nil
		}
		os.RemoveAll(dir)
	}
	return Materialize(sc, dir)
}

// Seal stamps the view's scope directories as not yet listed, remembers
// their identities and takes the mark that later changes are measured
// against. Materialize and Clone end with it. Call it again after changing
// the view before a task runs in it, for example after creating mount
// points for dependency directories: creating an entry moves the change
// time of the directory holding it, which Probe would otherwise count as a
// listing. Directories that are not scope directories are ignored.
//
// Seal must not be called once a task has run in the view: it would wipe
// out the task's traces in the directories.
func (v *View) Seal() error {
	ids := make([]fsx.ID, len(v.dirs))
	// Deepest first: stamping a directory does not list its parent, but
	// being explicit keeps the sentinel the final write everywhere.
	for i := len(v.dirs) - 1; i >= 0; i-- {
		p := filepath.Join(v.Dir, filepath.FromSlash(v.dirs[i]))
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("view: %s is not a directory", p)
		}
		if err := fsx.MarkUnread(p, fi.ModTime()); err != nil {
			return err
		}
		ids[i] = fsx.Identify(fi)
	}
	mark, err := ctimeMark(filepath.Dir(v.Dir))
	if err != nil {
		return fmt.Errorf("view: %w", err)
	}
	v.dirIDs = ids
	v.mark = mark
	return nil
}

// Clone makes dir a second view with the same content as v, which must not
// have been handed to a task. Where the file system copies a whole tree in
// one call this is far cheaper than Materialize; elsewhere it fails with
// fsx.ErrNoTreeClone and the caller builds the view file by file.
//
// Everything in v's directory is copied, including what was added to it
// after Materialize, such as mirrored dependency directories.
//
// turn, when not nil, is called before the tree is copied and the function
// it returns right after. A caller that makes many views at once uses it to
// decide whose copy is made first: the file system makes one at a time.
func (v *View) Clone(dir string, turn func() (done func())) (*View, error) {
	done := func() {}
	if turn != nil {
		done = turn()
	}
	err := fsx.CloneTree(v.Dir, dir)
	done()
	if err != nil {
		os.RemoveAll(dir) // a failed tree clone can leave a partial copy
		return nil, err
	}
	paths := v.paths
	c := &View{Dir: dir, scope: v.scope, paths: paths, fileIDs: make([]fsx.ID, len(paths)), dirs: v.dirs}
	// The copies keep their originals' timestamps. Check anyway: a file
	// that does not carry the sentinel would look read before the task
	// has started. The same look gives each copy's identity.
	errs := make([]error, len(paths))
	each(len(paths), func(i int) {
		e, _ := c.scope.Snap.Get(paths[i])
		if e.Mode == gitx.ModeSymlink {
			return
		}
		p := filepath.Join(dir, filepath.FromSlash(paths[i]))
		fi, err := os.Lstat(p)
		if err != nil {
			errs[i] = err
			return
		}
		c.fileIDs[i] = fsx.Identify(fi)
		if fsx.WasAccessed(fi) {
			errs[i] = fsx.MarkUnread(p, fi.ModTime())
		}
	})
	for i, err := range errs {
		if err != nil {
			os.RemoveAll(dir)
			return nil, fmt.Errorf("view %s: %w", paths[i], err)
		}
	}
	if err := c.Seal(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return c, nil
}

// each calls fn(0..n-1) from a few goroutines and waits for all of them.
func each(n int, fn func(i int)) {
	var wg sync.WaitGroup
	next := make(chan int, 256)
	for w := 0; w < fsx.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
}

// markTimeout bounds the wait for the file system's ctime clock to advance.
// It advances in steps of a few milliseconds on Linux and is finer on APFS;
// the bound only matters on file systems with whole-second timestamps.
const markTimeout = 3 * time.Second

// ctimeMark returns a time T such that every file changed before the call
// has ctime <= T and every file changed after it returns gets ctime > T, by
// the clock of the file system holding dir. File systems stamp ctime from a
// coarse clock, so T is read from a marker file created now, and the call
// returns only once a later marker shows that the clock has moved past T.
func ctimeMark(dir string) (time.Time, error) {
	var markers []string
	defer func() {
		for _, m := range markers {
			os.Remove(m)
		}
	}()
	create := func() (time.Time, error) {
		f, err := os.CreateTemp(dir, ".dejamo-mark-")
		if err != nil {
			return time.Time{}, err
		}
		markers = append(markers, f.Name())
		fi, err := f.Stat()
		f.Close()
		if err != nil {
			return time.Time{}, err
		}
		return fsx.Ctime(fi), nil
	}
	mark, err := create()
	if err != nil {
		return time.Time{}, err
	}
	deadline := time.Now().Add(markTimeout)
	for {
		later, err := create()
		if err != nil {
			return time.Time{}, err
		}
		if later.After(mark) {
			return mark, nil
		}
		if time.Now().After(deadline) {
			return time.Time{}, fmt.Errorf("the change time of files in %s does not advance", dir)
		}
		// Keep one marker besides the first: removing them as we go keeps
		// the directory small while waiting on a coarse clock.
		if len(markers) > 1 {
			os.Remove(markers[len(markers)-1])
			markers = markers[:len(markers)-1]
		}
		time.Sleep(500 * time.Microsecond)
	}
}

// place puts the scope file rel into the view and returns the identity of
// what it created, zero for a symlink.
func (v *View) place(rel string) (fsx.ID, error) {
	e, _ := v.scope.Snap.Get(rel)
	src := filepath.Join(v.scope.Snap.Dir, filepath.FromSlash(rel))
	dst := filepath.Join(v.Dir, filepath.FromSlash(rel))
	if e.Mode == gitx.ModeSymlink {
		target, err := os.Readlink(src)
		if err != nil {
			return fsx.ID{}, err
		}
		return fsx.ID{}, os.Symlink(target, dst)
	}
	perm := os.FileMode(0o644)
	if e.Mode == gitx.ModeExec {
		perm = 0o755
	}
	if _, err := fsx.CloneFile(src, dst, perm); err != nil {
		return fsx.ID{}, err
	}
	fi, err := os.Lstat(dst)
	if err != nil {
		return fsx.ID{}, err
	}
	id := fsx.Identify(fi)
	if fsx.WasAccessed(fi) {
		// The clone did not inherit the sentinel (a filesystem that copies
		// instead of cloning): stamp it.
		srcInfo, err := os.Lstat(src)
		if err != nil {
			return fsx.ID{}, err
		}
		return id, fsx.MarkUnread(dst, srcInfo.ModTime())
	}
	return id, nil
}

// Usage is what a task did to its view.
type Usage struct {
	Read   []string // scope files that were read (or removed), sorted
	Listed []string // scope directories that were listed (or removed), sorted; "" is the root
}

// Probe reports which scope files were read and which directories were
// listed since the view was last sealed.
//
// Everything Probe looks at is in a directory the task could write to, so it
// trusts nothing it cannot verify: a file counts as unread, and a directory
// as unlisted, only when its path still leads to the file or directory the
// view put there, that still carries the sentinel access time and has not
// changed since the mark. Everything else counts as read or listed, so a
// task that moves its view around (renames a directory it has read away and
// an untouched copy in, puts a symlink where a directory was, stamps a
// listed directory's access time back) cannot hide what it did. Paths that
// cannot be examined count as read or listed rather than failing the probe.
//
// The error result is kept for callers; no outcome of the task's doing
// produces an error, and Probe currently always returns nil.
func (v *View) Probe() (Usage, error) {
	var u Usage
	for i, rel := range v.paths {
		e, _ := v.scope.Snap.Get(rel)
		if e.Mode == gitx.ModeSymlink {
			// Following a symlink does not reliably move its access time,
			// so symlinks always count as read. There are few of them.
			u.Read = append(u.Read, rel)
			continue
		}
		// Any error counts as a read: the file was removed (assume it was
		// read first), a directory above it was made unreadable or replaced
		// by a file, or a symlink loop was put in its way. A file that is
		// no longer a regular file, is another file than the one placed
		// (a copy renamed over it, or reached through a swapped directory),
		// has a moved access time, or changed after the mark (an access time
		// put back, a write, chmod, a new hard link) counts as read too. That
		// over-reports writes, but never hides a read.
		fi, err := os.Lstat(filepath.Join(v.Dir, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() || !v.untouched(fi, idAt(v.fileIDs, i)) {
			u.Read = append(u.Read, rel)
		}
	}
	// Directories follow the same rule. The change-time part means that
	// creating, renaming or removing an entry in a directory counts as
	// listing it, which over-reports; without it, a listing followed by
	// putting the directory's access time back would go unseen.
	for i, d := range v.dirs {
		fi, err := os.Lstat(filepath.Join(v.Dir, filepath.FromSlash(d)))
		if err != nil || !fi.IsDir() || !v.untouched(fi, idAt(v.dirIDs, i)) {
			u.Listed = append(u.Listed, d)
		}
	}
	sort.Strings(u.Read)
	sort.Strings(u.Listed)
	return u, nil
}

// untouched reports whether fi describes the file or directory with the
// identity id, with the sentinel access time and no change after the mark.
// The zero identity, which means unknown, is never untouched.
func (v *View) untouched(fi os.FileInfo, id fsx.ID) bool {
	return id != (fsx.ID{}) &&
		fsx.Identify(fi) == id &&
		!fsx.WasAccessed(fi) &&
		!fsx.Ctime(fi).After(v.mark)
}

func idAt(ids []fsx.ID, i int) fsx.ID {
	if i < len(ids) {
		return ids[i]
	}
	return fsx.ID{}
}

// Everything returns a Usage that assumes the whole scope was read and every
// directory listed. It is what a run falls back to when reads cannot be
// observed.
func (v *View) Everything() Usage {
	return Usage{Read: append([]string(nil), v.paths...), Listed: append([]string(nil), v.dirs...)}
}

// TrackerWorks reports whether the filesystem holding dir moves access times
// on reads and on directory listings the way Probe relies on.
func TrackerWorks(dir string) bool {
	trackerOnce.Do(func() { trackerOK = probeTracker(dir) })
	return trackerOK
}

// CopiesHideReads reports whether, on the filesystem holding dir, a task can
// copy a file without its access time moving, through copy_file_range(2) or
// a clone. Where it can, reads are tracked only when something stops those
// calls: the Linux sandbox's system call filter does.
func CopiesHideReads(dir string) bool {
	copiesOnce.Do(func() { copiesHidden = copiesHideReads(dir) })
	return copiesHidden
}

var (
	trackerOnce  sync.Once
	trackerOK    bool
	copiesOnce   sync.Once
	copiesHidden bool
)

func probeTracker(dir string) bool {
	tmp, err := os.MkdirTemp(dir, ".probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "f")
	sub := filepath.Join(tmp, "d")
	if os.WriteFile(file, []byte("dejamo"), 0o644) != nil || os.Mkdir(sub, 0o755) != nil {
		return false
	}
	if os.WriteFile(filepath.Join(sub, "x"), nil, 0o644) != nil {
		return false
	}
	for _, p := range []string{file, sub} {
		fi, err := os.Lstat(p)
		if err != nil || fsx.MarkUnread(p, fi.ModTime()) != nil {
			return false
		}
	}
	// A stat must not count as a read.
	if fi, err := os.Lstat(file); err != nil || fsx.WasAccessed(fi) {
		return false
	}
	if _, err := os.ReadFile(file); err != nil {
		return false
	}
	if _, err := os.ReadDir(sub); err != nil {
		return false
	}
	for _, p := range []string{file, sub} {
		fi, err := os.Lstat(p)
		if err != nil || !fsx.WasAccessed(fi) {
			return false
		}
	}
	return true
}

// MirrorMount makes the directory rel of the real repository available in
// the view without copying it, for dependency trees such as node_modules
// that are identified by a lockfile rather than read file by file.
//
// The mirror is a real directory whose entries are symlinks to the real
// entries. Links that point back into the repository (workspace packages)
// are re-aimed at the view, so a workspace package resolves to the frozen
// copy and never to the live work tree.
func MirrorMount(repoRoot, viewRoot, rel string, mountNames map[string]bool) error {
	realDir := filepath.Join(repoRoot, filepath.FromSlash(rel))
	if fi, err := os.Stat(realDir); err != nil || !fi.IsDir() {
		return nil // nothing installed there
	}
	return mirrorDir(repoRoot, viewRoot, realDir, filepath.Join(viewRoot, filepath.FromSlash(rel)), mountNames, 0)
}

func mirrorDir(repoRoot, viewRoot, realDir, viewDir string, mountNames map[string]bool, depth int) error {
	if err := os.MkdirAll(viewDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		realPath := filepath.Join(realDir, name)
		viewPath := filepath.Join(viewDir, name)
		switch {
		case e.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(realPath)
			if err != nil {
				return err
			}
			abs := target
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(realDir, target)
			}
			abs = filepath.Clean(abs)
			if relToRepo, ok := inside(repoRoot, abs); ok && !underMount(relToRepo, mountNames) {
				newTarget, err := filepath.Rel(viewDir, filepath.Join(viewRoot, relToRepo))
				if err != nil {
					return err
				}
				if err := os.Symlink(newTarget, viewPath); err != nil {
					return err
				}
				continue
			}
			if err := os.Symlink(abs, viewPath); err != nil {
				return err
			}
		case e.IsDir() && depth == 0 && (strings.HasPrefix(name, "@") || name == ".bin"):
			if err := mirrorDir(repoRoot, viewRoot, realPath, viewPath, mountNames, depth+1); err != nil {
				return err
			}
		default:
			if err := os.Symlink(realPath, viewPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func inside(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func underMount(rel string, mountNames map[string]bool) bool {
	for _, part := range strings.Split(rel, "/") {
		if mountNames[part] {
			return true
		}
	}
	return false
}
