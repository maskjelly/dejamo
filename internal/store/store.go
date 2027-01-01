// Package store keeps records. A store is addressed by the first-level key:
// everything known about a task with those inputs lives under it, one record
// for each manifest that each signer vouched for.
package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Store is a place records are read from and written to.
type Store interface {
	// Name describes the store in messages.
	Name() string
	// List returns the names of the entries stored under key, newest first
	// where the store knows the order. key must satisfy ValidKey; names that
	// do not satisfy ValidName are never listed.
	List(key string) ([]string, error)
	// Get returns the encoded entry. key and name must satisfy ValidKey and
	// ValidName.
	Get(key, name string) ([]byte, error)
	// Put stores an encoded entry. key and name must satisfy ValidKey and
	// ValidName.
	Put(key, name string, data []byte) error
	// Flush makes pending writes durable and visible to other machines.
	Flush() error
}

// Open returns the store named by spec:
//
//	dir:PATH            a directory, relative to repoRoot unless absolute
//	git:REMOTE[#REF]    a ref in a git remote, by default refs/dejamo/records
func Open(spec, repoRoot string) (Store, error) {
	kind, rest, ok := strings.Cut(spec, ":")
	if !ok {
		return nil, fmt.Errorf("store %q: want dir:PATH or git:REMOTE[#REF]", spec)
	}
	switch kind {
	case "dir":
		p := rest
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoRoot, p)
		}
		return NewDir(p), nil
	case "git":
		remote, ref, _ := strings.Cut(rest, "#")
		if ref == "" {
			ref = DefaultGitRef
		}
		return NewGit(repoRoot, remote, ref), nil
	}
	return nil, fmt.Errorf("store %q: unknown kind %q", spec, kind)
}

// recordPath is the layout shared by every store. key and name must be valid.
func recordPath(key, name string) string {
	return "r/" + key[:2] + "/" + key + "/" + name + ".json"
}

// ErrInvalid is wrapped by the errors returned for a malformed key or name.
var ErrInvalid = errors.New("invalid key or name")

// maxNameLen is the longest entry name a store accepts.
const maxNameLen = 128

// ValidKey reports whether key is a store key: 64 lowercase hex characters.
func ValidKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// ValidName reports whether name is an entry name: 1 to 128 lowercase
// letters and digits. Stores treat names as opaque otherwise.
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > maxNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'z') {
			return false
		}
	}
	return true
}

func checkKey(key string) error {
	if !ValidKey(key) {
		return fmt.Errorf("store: key %q: %w", key, ErrInvalid)
	}
	return nil
}

func checkEntry(key, name string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if !ValidName(name) {
		return fmt.Errorf("store: name %q: %w", name, ErrInvalid)
	}
	return nil
}

// parseRecordPath splits r/<k2>/<key>/<name>.json. ok is false for any path
// that is not a valid entry of the layout.
func parseRecordPath(p string) (key, name string, ok bool) {
	parts := strings.Split(p, "/")
	if len(parts) != 4 || parts[0] != "r" || !strings.HasSuffix(parts[3], ".json") {
		return "", "", false
	}
	key, name = parts[2], strings.TrimSuffix(parts[3], ".json")
	if !ValidKey(key) || parts[1] != key[:2] || !ValidName(name) {
		return "", "", false
	}
	return key, name, true
}

// expiry holds the function set by SetExpiry. The zero value keeps
// everything.
type expiry struct {
	f atomic.Pointer[func(string) bool]
}

func (e *expiry) set(f func(string) bool) {
	if f == nil {
		e.f.Store(nil)
		return
	}
	e.f.Store(&f)
}

// expired reports whether the entry called name should be dropped.
func (e *expiry) expired(name string) bool {
	f := e.f.Load()
	return f != nil && (*f)(name)
}

// active reports whether an expiry function is set.
func (e *expiry) active() bool { return e.f.Load() != nil }

// Dir is a store in a local directory.
type Dir struct {
	root string
	exp  expiry

	// now and sweepEvery default to time.Now and DirSweepInterval; tests
	// replace them.
	now        func() time.Time
	sweepEvery time.Duration
}

// DirSweepInterval is how often Dir.Flush sweeps expired entries.
const DirSweepInterval = 24 * time.Hour

// sweepMarker is the file in a Dir root whose modification time records the
// last sweep. Its name cannot clash with the r/ layout.
const sweepMarker = ".dejamo-swept"

// NewDir returns a directory store rooted at root.
func NewDir(root string) *Dir { return &Dir{root: root} }

// Name implements Store.
func (d *Dir) Name() string { return "dir:" + d.root }

// SetExpiry sets the function that decides which entries are expired. nil,
// the default, keeps everything. Expired entries are never listed, are
// removed from a key's directory when Put writes into it, and are removed
// from the whole store by Flush at most once per DirSweepInterval.
func (d *Dir) SetExpiry(expired func(name string) bool) { d.exp.set(expired) }

func (d *Dir) keyDir(key string) string {
	return filepath.Join(d.root, "r", key[:2], key)
}

// List implements Store. Names are newest first by modification time.
func (d *Dir) List(key string) ([]string, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(d.keyDir(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type item struct {
		name string
		mod  int64
	}
	var items []item
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !ValidName(name) || d.exp.expired(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name, info.ModTime().UnixNano()})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mod != items[j].mod {
			return items[i].mod > items[j].mod
		}
		return items[i].name < items[j].name
	})
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = it.name
	}
	return names, nil
}

// Get implements Store.
func (d *Dir) Get(key, name string) ([]byte, error) {
	if err := checkEntry(key, name); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(d.root, filepath.FromSlash(recordPath(key, name))))
}

// Put implements Store. It also removes the expired entries of the key's
// directory, other than the one written.
func (d *Dir) Put(key, name string, data []byte) error {
	if err := checkEntry(key, name); err != nil {
		return err
	}
	dir := d.keyDir(key)
	p := filepath.Join(dir, name+".json")
	var tmp *os.File
	var err error
	// A sweep in another process may remove the directory, or its parent,
	// while this creates them; once the temporary file is in it, it is not
	// empty and stays. Depending on the moment, the failure is ENOENT or (on
	// macOS) EINVAL, so retry on any error and report the last one.
	for attempt := 0; attempt < 10; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Millisecond)
		}
		if err = os.MkdirAll(dir, 0o755); err != nil {
			continue
		}
		if tmp, err = os.CreateTemp(dir, ".tmp-*"); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if d.exp.active() {
		d.removeExpired(dir, name)
	}
	return nil
}

// removeExpired removes the expired entries of one key directory, except
// keep. Errors are ignored: another process may be doing the same.
func (d *Dir) removeExpired(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || name == keep || !ValidName(name) || !d.exp.expired(name) {
			continue
		}
		os.Remove(filepath.Join(dir, e.Name()))
	}
}

// Flush implements Store. Writes are durable once Put returns; Flush only
// sweeps expired entries out of the whole store, at most once per
// DirSweepInterval across every process sharing the directory. The sweep is
// best effort and never makes Flush fail.
func (d *Dir) Flush() error {
	if !d.exp.active() {
		return nil
	}
	now := time.Now
	if d.now != nil {
		now = d.now
	}
	every := DirSweepInterval
	if d.sweepEvery > 0 {
		every = d.sweepEvery
	}
	t := now()
	marker := filepath.Join(d.root, sweepMarker)
	if info, err := os.Stat(marker); err == nil {
		if age := t.Sub(info.ModTime()); age >= 0 && age < every {
			return nil
		}
	} else if _, err := os.Stat(d.root); err != nil {
		return nil // no store yet, nothing to sweep
	}
	// Claim the sweep before doing it, so that processes flushing at about
	// the same time mostly skip it. Two sweeps at once are harmless.
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil
	}
	f.Close()
	if err := os.Chtimes(marker, t, t); err != nil {
		return nil
	}
	d.sweep()
	return nil
}

// sweep removes every expired entry, then the directories that became
// empty. It reads directory listings only.
func (d *Dir) sweep() {
	top := filepath.Join(d.root, "r")
	shards, err := os.ReadDir(top)
	if err != nil {
		return
	}
	for _, s := range shards {
		if !s.IsDir() {
			continue
		}
		shard := filepath.Join(top, s.Name())
		keys, err := os.ReadDir(shard)
		if err != nil {
			continue
		}
		for _, k := range keys {
			if !k.IsDir() || !ValidKey(k.Name()) {
				continue
			}
			dir := filepath.Join(shard, k.Name())
			d.removeExpired(dir, "")
			os.Remove(dir) // fails unless empty
		}
		os.Remove(shard) // fails unless empty
	}
}

// Multi reads from every store and writes to every store. It checks keys and
// names itself, so stores it wraps are never asked for an invalid entry.
type Multi struct{ Stores []Store }

// Name implements Store.
func (m *Multi) Name() string {
	names := make([]string, len(m.Stores))
	for i, s := range m.Stores {
		names[i] = s.Name()
	}
	return strings.Join(names, " + ")
}

// List implements Store. Ids are tagged with the store they came from by
// position, so Get asks the right one.
func (m *Multi) List(key string) ([]string, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]struct{}{}
	var firstErr error
	for _, s := range m.Stores {
		ids, err := s.List(key)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", s.Name(), err)
			}
			continue
		}
		for _, id := range ids {
			if !ValidName(id) {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// Get implements Store.
func (m *Multi) Get(key, id string) ([]byte, error) {
	if err := checkEntry(key, id); err != nil {
		return nil, err
	}
	var lastErr error
	for _, s := range m.Stores {
		b, err := s.Get(key, id)
		if err == nil {
			return b, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return nil, lastErr
}

// Put implements Store.
func (m *Multi) Put(key, id string, data []byte) error {
	if err := checkEntry(key, id); err != nil {
		return err
	}
	var firstErr error
	for _, s := range m.Stores {
		if err := s.Put(key, id, data); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", s.Name(), err)
		}
	}
	return firstErr
}

// Flush implements Store.
func (m *Multi) Flush() error {
	var firstErr error
	for _, s := range m.Stores {
		if err := s.Flush(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", s.Name(), err)
		}
	}
	return firstErr
}

// SetExpiry forwards expired to every store that has a SetExpiry method.
func (m *Multi) SetExpiry(expired func(name string) bool) {
	for _, s := range m.Stores {
		if e, ok := s.(interface{ SetExpiry(func(string) bool) }); ok {
			e.SetExpiry(expired)
		}
	}
}

// Close forwards to every store that has a Close method and returns the
// first error.
func (m *Multi) Close() error {
	var firstErr error
	for _, s := range m.Stores {
		if c, ok := s.(interface{ Close() error }); ok {
			if err := c.Close(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", s.Name(), err)
			}
		}
	}
	return firstErr
}
