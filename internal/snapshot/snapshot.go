// Package snapshot captures the exact content a run is about: every file of
// the repository with its git mode and an id of its content, frozen at one
// instant.
//
// A work-tree snapshot is materialized as copy-on-write clones in a base
// directory, and the ids are computed from the clones. What a task later
// reads is therefore exactly what the ids describe, even when the work tree
// keeps changing while tasks run.
//
// A file's id is the git blob id of the bytes a task reads, which are the
// bytes of the work tree. For most files that is also the id git stores, so
// a snapshot of a commit's tree and a snapshot of its checkout agree without
// reading anything. Where git converts a file on checkout the two differ;
// see checkout.go.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
	"github.com/maskjelly/dejamo/internal/glob"
)

// Entry is one file or symlink of a snapshot.
type Entry struct {
	Path string
	Mode uint32
	ID   string
}

// ModeString renders the git mode the way manifests store it.
func (e Entry) ModeString() string { return fmt.Sprintf("%o", e.Mode) }

// Snapshot is a set of entries. The entries never change; Dir is set once,
// by UseDir, when a snapshot that only described the work tree turns out to
// match its frozen copy.
type Snapshot struct {
	Format string // git object format: "sha1" or "sha256"
	Dir    string // directory holding the frozen files; empty when there are none to run on
	Source string // human description, e.g. "work tree" or a commit id

	entries map[string]Entry
	paths   []string
}

// Get returns the entry at path.
func (s *Snapshot) Get(p string) (Entry, bool) {
	e, ok := s.entries[p]
	return e, ok
}

// Paths returns every path in sorted order. The slice must not be modified.
func (s *Snapshot) Paths() []string { return s.paths }

// Len returns the number of entries.
func (s *Snapshot) Len() int { return len(s.paths) }

func newSnapshot(format, dir, source string, entries []Entry) *Snapshot {
	s := &Snapshot{Format: format, Dir: dir, Source: source, entries: make(map[string]Entry, len(entries))}
	for _, e := range entries {
		s.entries[e.Path] = e
		s.paths = append(s.paths, e.Path)
	}
	sort.Strings(s.paths)
	return s
}

// FromTree builds a snapshot from a commit's tree: the content a fresh
// checkout of the commit would have. It needs no checkout, and no blobs
// beyond the .gitattributes files and the few files git converts on the way
// out, so it works in a clone made without file contents.
func FromTree(root, rev string, skip func(string) bool) (*Snapshot, error) {
	list, err := gitx.ListTree(root, rev)
	if err != nil {
		return nil, err
	}
	format := gitx.ObjectFormat(root)
	entries := make([]Entry, 0, len(list))
	for _, t := range list {
		if t.Mode == gitx.ModeGitlink || (skip != nil && skip(t.Path)) {
			continue
		}
		entries = append(entries, Entry{Path: t.Path, Mode: t.Mode, ID: t.ID})
	}
	if err := checkedOutIDs(root, rev, format, entries); err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", rev, err)
	}
	return newSnapshot(format, "", rev, entries), nil
}

// Same reports whether both snapshots hold the same paths with the same
// modes and ids.
func (s *Snapshot) Same(o *Snapshot) bool {
	if len(s.paths) != len(o.paths) || s.Format != o.Format {
		return false
	}
	for p, e := range s.entries {
		if oe, ok := o.entries[p]; !ok || oe != e {
			return false
		}
	}
	return true
}

// UseDir gives s the directory of frozen, a frozen copy of the content s
// describes, so that tasks can run on it. It reports false and changes
// nothing when frozen holds something else.
func (s *Snapshot) UseDir(frozen *Snapshot) bool {
	if frozen.Dir == "" || !s.Same(frozen) {
		return false
	}
	s.Dir = frozen.Dir
	return true
}

// FromStatus describes the work tree at root without copying or reading
// most of it. For a tracked file that git considers unmodified and writes to
// the work tree as stored, the id is the one in the index, which git vouches
// for with the file's size and timestamps. Every other file is read and
// hashed: modified and untracked files, and files git converts on checkout,
// whose bytes on disk are not the stored ones.
//
// The result has no directory to run on. It answers which results already
// exist. Before anything runs, FromWorktree freezes the work tree, reading
// every file, and UseDir tells whether this description held.
func FromStatus(root string, skip func(string) bool) (*Snapshot, error) {
	type listing struct {
		paths []string
		index map[string]string
		err   error
	}
	listed := make(chan listing, 1)
	go func() {
		paths, index, err := listWorktree(root)
		listed <- listing{paths, index, err}
	}()
	type config struct {
		co  *checkout
		err error
	}
	configured := make(chan config, 1)
	go func() {
		co, err := readCheckout(root)
		configured <- config{co, err}
	}()
	// Tracked files whose content, type or mode differs from the index.
	// git compares sizes and timestamps and reads a file only when those
	// cannot settle it.
	out, err := gitx.Run(root, "ls-files", "-z", "-m")
	l, c := <-listed, <-configured
	if err != nil {
		return nil, err
	}
	if l.err != nil {
		return nil, l.err
	}
	if c.err != nil {
		return nil, c.err
	}
	modified := map[string]struct{}{}
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) > 0 {
			modified[string(rec)] = struct{}{}
		}
	}
	format := gitx.ObjectFormat(root)
	entries := make([]Entry, 0, len(l.paths))
	var hash []int      // entries to read and hash
	var stored []string // files whose id is, so far, the one in the index
	at := map[string]int{}
	for _, p := range l.paths {
		if skip != nil && skip(p) {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(p))
		fi, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				continue // deleted
			}
			return nil, err
		}
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return nil, err
			}
			entries = append(entries, Entry{Path: p, Mode: gitx.ModeSymlink, ID: gitx.BlobID(format, []byte(target))})
		case fi.Mode().IsRegular():
			mode := uint32(gitx.ModeFile)
			if fi.Mode()&0o100 != 0 {
				mode = gitx.ModeExec
			}
			id, tracked := l.index[p]
			if _, changed := modified[p]; !tracked || id == "" || changed {
				hash = append(hash, len(entries))
				id = ""
			} else {
				stored = append(stored, p)
				at[p] = len(entries)
			}
			entries = append(entries, Entry{Path: p, Mode: mode, ID: id})
		}
	}
	// The index id of a file git converts on checkout does not describe the
	// bytes on disk.
	conv, err := c.co.conversions(root, nil, nil, false, stored)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	for _, p := range stored {
		if _, ok := conv[p]; ok {
			hash = append(hash, at[p])
		}
	}
	if len(hash) > 0 {
		paths := make([]string, len(hash))
		for k, i := range hash {
			paths[k] = entries[i].Path
		}
		ids, err := hashFiles(format, root, paths)
		if err != nil {
			return nil, fmt.Errorf("snapshot: %w", err)
		}
		for k, i := range hash {
			entries[i].ID = ids[k]
		}
	}
	return newSnapshot(format, "", "work tree", entries), nil
}

// FromWorktree freezes the work tree at root into baseDir, which must not
// exist yet, and returns the snapshot of what was frozen. Tracked files and
// untracked files that are not ignored are included; skip removes paths.
func FromWorktree(root, baseDir string, skip func(string) bool) (*Snapshot, error) {
	listed, _, err := listWorktree(root)
	if err != nil {
		return nil, err
	}
	format := gitx.ObjectFormat(root)
	paths := listed[:0:0]
	dirs := map[string]struct{}{"": {}}
	for _, p := range listed {
		if skip != nil && skip(p) {
			continue
		}
		paths = append(paths, p)
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			if _, ok := dirs[d]; ok {
				break
			}
			dirs[d] = struct{}{}
		}
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, err
	}
	dirList := make([]string, 0, len(dirs))
	for d := range dirs {
		dirList = append(dirList, d)
	}
	sort.Strings(dirList)
	for _, d := range dirList {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Join(baseDir, filepath.FromSlash(d)), 0o755); err != nil {
			return nil, err
		}
	}

	type result struct {
		entry Entry
		ok    bool
		err   error
	}
	results := make([]result, len(paths))
	var wg sync.WaitGroup
	next := make(chan int, 256)
	for w := 0; w < fsx.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				e, ok, err := freezeOne(root, baseDir, format, paths[i])
				results[i] = result{e, ok, err}
			}
		}()
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()

	entries := make([]Entry, 0, len(paths))
	for i, r := range results {
		if r.err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", paths[i], r.err)
		}
		if r.ok {
			entries = append(entries, r.entry)
		}
	}
	return newSnapshot(format, baseDir, "work tree", entries), nil
}

// listWorktree lists the files of the work tree that git tracks or would
// track, like gitx.ListWorktree, and in the same git command reads the
// index: index maps every tracked path to its staged blob id, or to "" when
// the path is unmerged.
func listWorktree(root string) (paths []string, index map[string]string, err error) {
	out, err := gitx.Run(root, "ls-files", "-z", "-t", "-s", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, nil, err
	}
	index = make(map[string]string, 1024)
	seen := make(map[string]struct{}, 1024)
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<tag> <path>" for untracked files,
		// "<tag> <mode> <id> <stage>\t<path>" for index entries.
		if len(rec) < 3 || rec[1] != ' ' {
			return nil, nil, fmt.Errorf("git ls-files: unexpected record %q", rec)
		}
		var p string
		if rec[0] == '?' {
			p = string(rec[2:])
		} else {
			tab := bytes.IndexByte(rec, '\t')
			if tab < 0 {
				return nil, nil, fmt.Errorf("git ls-files: unexpected record %q", rec)
			}
			meta := strings.Fields(string(rec[2:tab]))
			if len(meta) != 3 {
				return nil, nil, fmt.Errorf("git ls-files: unexpected record %q", rec)
			}
			p = string(rec[tab+1:])
			if prev, dup := index[p]; meta[2] != "0" || (dup && prev == "") {
				index[p] = "" // unmerged: whatever is on disk is a modification
			} else {
				index[p] = meta[1]
			}
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	return paths, index, nil
}

// freezeOne clones one work-tree path into the base directory and returns its
// entry, computed from the clone. ok is false for paths that are gone or are
// not files (a deleted file, a submodule directory).
func freezeOne(root, baseDir, format, rel string) (Entry, bool, error) {
	src := filepath.Join(root, filepath.FromSlash(rel))
	dst := filepath.Join(baseDir, filepath.FromSlash(rel))
	fi, err := os.Lstat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, false, nil
		}
		return Entry{}, false, err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return Entry{}, false, err
		}
		if err := os.Symlink(target, dst); err != nil {
			return Entry{}, false, err
		}
		if err := fsx.MarkUnread(dst, fi.ModTime()); err != nil {
			return Entry{}, false, err
		}
		return Entry{Path: rel, Mode: gitx.ModeSymlink, ID: gitx.BlobID(format, []byte(target))}, true, nil
	case fi.Mode().IsRegular():
		mode := uint32(gitx.ModeFile)
		perm := os.FileMode(0o644)
		// Git records 100755 exactly when the owner may execute the file.
		if fi.Mode()&0o100 != 0 {
			mode = gitx.ModeExec
			perm = 0o755
		}
		if _, err := fsx.CloneFile(src, dst, perm); err != nil {
			if os.IsNotExist(err) {
				return Entry{}, false, nil
			}
			return Entry{}, false, err
		}
		id, err := gitx.BlobIDFile(format, dst)
		if err != nil {
			return Entry{}, false, err
		}
		// Hashing read the clone; put the sentinel back so that clones of
		// this file start out unread.
		if err := fsx.MarkUnread(dst, fi.ModTime()); err != nil {
			return Entry{}, false, err
		}
		return Entry{Path: rel, Mode: mode, ID: id}, true, nil
	default:
		return Entry{}, false, nil
	}
}

// Scoped is the part of a snapshot a task may see.
type Scoped struct {
	Snap  *Snapshot
	paths []string
	set   map[string]struct{}
	kids  map[string][]string // dir -> sorted "<type><name>" lines
}

// Scope selects the entries matched by set.
func (s *Snapshot) Scope(set *glob.Set) *Scoped {
	sc := &Scoped{Snap: s, set: make(map[string]struct{}), kids: make(map[string][]string)}
	seenDir := map[string]struct{}{"": {}}
	sc.kids[""] = nil
	for _, p := range s.paths {
		if !set.Match(p) {
			continue
		}
		sc.paths = append(sc.paths, p)
		sc.set[p] = struct{}{}
		e := s.entries[p]
		typ := "f"
		if e.Mode == gitx.ModeSymlink {
			typ = "l"
		}
		dir, name := splitPath(p)
		sc.kids[dir] = append(sc.kids[dir], typ+name)
		for dir != "" {
			if _, ok := seenDir[dir]; ok {
				break
			}
			seenDir[dir] = struct{}{}
			parent, dname := splitPath(dir)
			sc.kids[parent] = append(sc.kids[parent], "d"+dname)
			if _, ok := sc.kids[dir]; !ok {
				sc.kids[dir] = nil
			}
			dir = parent
		}
	}
	for d := range sc.kids {
		sort.Strings(sc.kids[d])
	}
	return sc
}

func splitPath(p string) (dir, name string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	return p[:i], p[i+1:]
}

// Paths returns the selected paths in sorted order.
func (sc *Scoped) Paths() []string { return sc.paths }

// Has reports whether path is selected.
func (sc *Scoped) Has(p string) bool {
	_, ok := sc.set[p]
	return ok
}

// Dirs returns every directory that holds a selected path, the root ("")
// included, in sorted order.
func (sc *Scoped) Dirs() []string {
	dirs := make([]string, 0, len(sc.kids))
	for d := range sc.kids {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs
}

// ListingHash identifies the names and kinds of dir's direct children within
// the scope. ok is false when the directory holds nothing in scope.
func (sc *Scoped) ListingHash(dir string) (string, bool) {
	kids, ok := sc.kids[dir]
	if !ok {
		return "", false
	}
	h := sha256.New()
	for _, k := range kids {
		h.Write([]byte(k))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32], true
}

// Digest identifies the whole scoped content: every selected path with its
// mode and id.
func (sc *Scoped) Digest() string {
	h := sha256.New()
	for _, p := range sc.paths {
		e := sc.Snap.entries[p]
		fmt.Fprintf(h, "%s\x00%o\x00%s\n", p, e.Mode, e.ID)
	}
	return hex.EncodeToString(h.Sum(nil))
}
