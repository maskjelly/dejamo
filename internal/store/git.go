package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maskjelly/dejamo/internal/gitx"
)

// DefaultGitRef is where a git store keeps its records.
const DefaultGitRef = "refs/dejamo/records"

// Git is a store kept in one ref of a git remote. Any forge that hosts the
// repository can therefore hold its records, with the repository's own
// access control and no extra service.
//
// The ref points at a parentless commit whose tree holds every record.
// Writers replace the commit with a compare-and-swap push, so concurrent
// jobs never lose each other's records and no history accumulates.
type Git struct {
	repo   string
	remote string
	ref    string
	local  string

	exp expiry
	cat *catFile

	mu      sync.Mutex
	loaded  bool
	loadErr error
	tip     string
	format  string // object format of repo, "" until needed
	paths   map[string]struct{}
	byKey   map[string][]string
	pending map[string][]byte
}

// NewGit returns a store in ref of remote, operated through the repository
// at repo.
func NewGit(repo, remote, ref string) *Git {
	sum := sha256.Sum256([]byte(remote + "\x00" + ref))
	g := &Git{
		repo:    repo,
		remote:  remote,
		ref:     ref,
		local:   fmt.Sprintf("refs/dejamo/cache/%x", sum[:6]),
		cat:     &catFile{dir: repo},
		pending: map[string][]byte{},
	}
	// A Git value dropped without Close must not leave its reader running.
	runtime.AddCleanup(g, func(c *catFile) { c.close() }, g.cat)
	return g
}

// SetExpiry sets the function that decides which entries are expired. nil,
// the default, keeps everything. Expired entries are never listed, and a
// Flush that publishes pending entries also removes the expired entries of
// the remote tree. A Flush with nothing pending changes nothing.
func (g *Git) SetExpiry(expired func(name string) bool) { g.exp.set(expired) }

// Close stops the helper process that Get reads through. The store stays
// usable: a later Get starts a new one.
func (g *Git) Close() error {
	g.cat.close()
	return nil
}

// Name implements Store.
func (g *Git) Name() string { return "git:" + g.remote + "#" + g.ref }

func (g *Git) load() error {
	if g.loaded {
		return g.loadErr
	}
	g.loaded = true
	g.loadErr = g.fetch()
	return g.loadErr
}

// fetch refreshes the local copy of the ref and re-reads its listing.
func (g *Git) fetch() error {
	g.tip = ""
	g.paths = map[string]struct{}{}
	g.byKey = map[string][]string{}
	// --no-filter: in a clone made without file contents (CI plans from
	// trees alone) the records themselves must still arrive in one go, not
	// one request per record.
	_, err := gitx.Run(g.repo, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-filter", g.remote, "+"+g.ref+":"+g.local)
	if err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") || strings.Contains(err.Error(), "could not find remote ref") {
			// Nothing stored yet. Forget any stale local copy.
			gitx.Run(g.repo, "update-ref", "-d", g.local)
			return nil
		}
		return err
	}
	out, err := gitx.Run(g.repo, "rev-parse", "--verify", "--quiet", g.local+"^{commit}")
	if err != nil {
		return nil
	}
	g.tip = strings.TrimSpace(string(out))
	list, err := gitx.Run(g.repo, "ls-tree", "-r", "-z", "--name-only", g.tip)
	if err != nil {
		return err
	}
	for _, p := range bytes.Split(list, []byte{0}) {
		if len(p) == 0 {
			continue
		}
		g.addPath(string(p))
	}
	return nil
}

func (g *Git) addPath(p string) {
	if _, dup := g.paths[p]; dup {
		return
	}
	g.paths[p] = struct{}{}
	// Paths that are not valid entries stay in the tree but are never listed.
	if key, name, ok := parseRecordPath(p); ok {
		g.byKey[key] = append(g.byKey[key], name)
	}
}

func (g *Git) dropPath(p string) {
	if _, ok := g.paths[p]; !ok {
		return
	}
	delete(g.paths, p)
	if key, name, ok := parseRecordPath(p); ok {
		names := g.byKey[key]
		for i, n := range names {
			if n == name {
				names = append(names[:i:i], names[i+1:]...)
				break
			}
		}
		if len(names) == 0 {
			delete(g.byKey, key)
		} else {
			g.byKey[key] = names
		}
	}
}

// List implements Store. Names are sorted.
func (g *Git) List(key string) ([]string, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.load(); err != nil {
		return nil, err
	}
	// Pending entries are listed from g.pending rather than g.byKey: byKey
	// mirrors the remote tree only, so a Put followed by a Flush (which adds
	// the path to byKey) or by a refetch cannot duplicate or drop a name.
	var names []string
	seen := map[string]struct{}{}
	add := func(name string) {
		if _, dup := seen[name]; dup || g.exp.expired(name) {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, name := range g.byKey[key] {
		add(name)
	}
	prefix := "r/" + key[:2] + "/" + key + "/"
	for p := range g.pending {
		if rest, ok := strings.CutPrefix(p, prefix); ok {
			add(strings.TrimSuffix(rest, ".json"))
		}
	}
	sort.Strings(names)
	return names, nil
}

// Get implements Store. Entries of the remote tree are read through one
// long-lived git cat-file --batch process.
func (g *Git) Get(key, name string) ([]byte, error) {
	if err := checkEntry(key, name); err != nil {
		return nil, err
	}
	p := recordPath(key, name)
	g.mu.Lock()
	if err := g.load(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if b, ok := g.pending[p]; ok {
		g.mu.Unlock()
		return append([]byte(nil), b...), nil
	}
	_, known := g.paths[p]
	tip := g.tip
	g.mu.Unlock()
	if !known || tip == "" {
		return nil, os.ErrNotExist
	}
	return g.cat.blob(tip + ":" + p)
}

// Put implements Store. The record becomes visible to other machines at the
// next Flush.
func (g *Git) Put(key, id string, data []byte) error {
	if err := checkEntry(key, id); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.load(); err != nil {
		return err
	}
	p := recordPath(key, id)
	g.pending[p] = append([]byte(nil), data...)
	return nil
}

// Flush implements Store. It publishes pending entries, retrying when
// another writer got there first. The published tree leaves out every
// expired entry. With nothing pending (or only expired entries pending) it
// does nothing.
func (g *Git) Flush() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for p := range g.pending {
		if _, name, ok := parseRecordPath(p); ok && g.exp.expired(name) {
			delete(g.pending, p)
		}
	}
	if len(g.pending) == 0 {
		return nil
	}
	if err := g.load(); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 14; attempt++ {
		if attempt > 0 {
			// Random, growing waits (at most about 4 s each, 40 s in all) so
			// that a large matrix of jobs finishing together spreads out.
			wait := 400 * attempt
			if wait > 4000 {
				wait = 4000
			}
			time.Sleep(time.Duration(100+rand.Intn(wait)) * time.Millisecond)
			pending := g.pending
			if err := g.fetch(); err != nil {
				return err
			}
			g.pending = pending
		}
		c, err := g.buildCommit()
		if err != nil {
			return err
		}
		lease := "--force-with-lease=" + g.ref + ":" + g.tip
		_, err = gitx.Run(g.repo, "push", "--quiet", "--no-verify", lease, g.remote, c.id+":"+g.ref)
		if err == nil {
			gitx.Run(g.repo, "update-ref", g.local, c.id)
			g.tip = c.id
			for _, p := range c.removed {
				g.dropPath(p)
			}
			for _, p := range c.added {
				g.addPath(p)
			}
			g.pending = map[string][]byte{}
			return nil
		}
		lastErr = err
		if !isLeaseRace(err) {
			return err
		}
	}
	return fmt.Errorf("could not publish records after several attempts: %w", lastErr)
}

func isLeaseRace(err error) bool {
	msg := err.Error()
	for _, s := range []string{"stale info", "rejected", "fetch first", "non-fast-forward", "failed to update ref", "cannot lock ref", "reference already exists"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// builtCommit is a commit made by buildCommit and how its tree differs from
// the tree at g.tip.
type builtCommit struct {
	id      string
	added   []string // pending paths written
	removed []string // expired paths of the old tree left out
}

// buildCommit writes a parentless commit holding the current remote tree
// minus its expired entries, plus the pending entries that are not expired.
func (g *Git) buildCommit() (builtCommit, error) {
	var c builtCommit
	tmp, err := os.MkdirTemp("", "dejamo-git-")
	if err != nil {
		return c, err
	}
	defer os.RemoveAll(tmp)

	for p := range g.pending {
		if _, name, ok := parseRecordPath(p); ok && g.exp.expired(name) {
			continue
		}
		c.added = append(c.added, p)
	}
	sort.Strings(c.added)
	if g.exp.active() {
		for p := range g.paths {
			if _, name, ok := parseRecordPath(p); ok && g.exp.expired(name) {
				c.removed = append(c.removed, p)
			}
		}
		sort.Strings(c.removed)
	}

	var list bytes.Buffer
	for i, p := range c.added {
		f := filepath.Join(tmp, fmt.Sprintf("blob-%d", i))
		if err := os.WriteFile(f, g.pending[p], 0o644); err != nil {
			return c, err
		}
		list.WriteString(f + "\n")
	}
	var ids []string
	if len(c.added) > 0 {
		out, err := gitx.RunInput(g.repo, nil, list.Bytes(), "hash-object", "-w", "--stdin-paths")
		if err != nil {
			return c, err
		}
		ids = strings.Fields(string(out))
		if len(ids) != len(c.added) {
			return c, errors.New("git hash-object returned an unexpected number of ids")
		}
	}

	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if g.tip != "" {
		if _, err := gitx.RunEnv(g.repo, env, "read-tree", g.tip); err != nil {
			return c, err
		}
	}
	var info bytes.Buffer
	if len(c.removed) > 0 {
		// Mode 0 with the null object id removes a path from the index.
		if g.format == "" {
			g.format = gitx.ObjectFormat(g.repo)
		}
		zero := strings.Repeat("0", 40)
		if g.format == "sha256" {
			zero = strings.Repeat("0", 64)
		}
		for _, p := range c.removed {
			fmt.Fprintf(&info, "0 %s\t%s\n", zero, p)
		}
	}
	for i, p := range c.added {
		fmt.Fprintf(&info, "100644 %s\t%s\n", ids[i], p)
	}
	if info.Len() > 0 {
		if _, err := gitx.RunInput(g.repo, env, info.Bytes(), "update-index", "--add", "--index-info"); err != nil {
			return c, err
		}
	}
	tree, err := gitx.RunEnv(g.repo, env, "write-tree")
	if err != nil {
		return c, err
	}
	ident := []string{
		"GIT_AUTHOR_NAME=dejamo", "GIT_AUTHOR_EMAIL=dejamo@localhost",
		"GIT_COMMITTER_NAME=dejamo", "GIT_COMMITTER_EMAIL=dejamo@localhost",
	}
	commit, err := gitx.RunEnv(g.repo, ident, "-c", "commit.gpgsign=false", "commit-tree", strings.TrimSpace(string(tree)), "-m", "dejamo records")
	if err != nil {
		return c, err
	}
	c.id = strings.TrimSpace(string(commit))
	return c, nil
}
