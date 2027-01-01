package snapshot

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
)

// A file's id stands for the bytes a task reads, and those are the bytes of
// the work tree. Git may write something else to the work tree than it
// stores: a .gitattributes file can ask for CRLF line endings, another
// encoding, an expanded $Id$ or a filter program such as Git LFS, and
// core.autocrlf or core.eol can do the same for a whole machine. The file
// then has one stored blob and other bytes on disk, and which bytes depends
// on attributes that the task never reads.
//
// So the stored id is used only for a file git writes out unchanged. For
// every other file the id is computed from the bytes themselves: from the
// work tree when there is one, and by letting git write the file out when a
// commit's tree is all there is.

// convertAttrs are the attributes that decide what git writes to the work
// tree for a path.
var convertAttrs = []string{"text", "eol", "crlf", "ident", "filter", "working-tree-encoding"}

// checkout is what a repository's configuration says about writing files to
// a work tree.
type checkout struct {
	// everywhere is set when core.autocrlf or core.eol can turn line endings
	// into CRLF for any file, whatever its attributes.
	everywhere bool
	// drivers holds the filter drivers the configuration defines. A filter
	// attribute that names any other driver does nothing.
	drivers map[string]bool
}

// readCheckout reads the configuration git itself would use in root.
func readCheckout(root string) (*checkout, error) {
	out, err := gitx.Run(root, "config", "--null", "--list")
	if err != nil {
		return nil, err
	}
	c := &checkout{drivers: map[string]bool{}}
	autocrlf, eol := "false", "lf"
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<key>\n<value>", or "<key>" alone for a variable given without a
		// value, which git reads as true.
		key, value, hasValue := strings.Cut(string(rec), "\n")
		if !hasValue {
			value = "true"
		}
		switch {
		case key == "core.autocrlf":
			autocrlf = strings.ToLower(value)
		case key == "core.eol":
			eol = strings.ToLower(value)
		case strings.HasPrefix(key, "filter."):
			if i := strings.LastIndexByte(key, '.'); i > len("filter.") {
				c.drivers[key[len("filter."):i]] = true
			}
		}
	}
	// Anything not known to leave line endings alone counts as converting.
	switch autocrlf {
	case "false", "no", "off", "0", "input", "":
	default:
		c.everywhere = true
	}
	switch eol {
	case "lf", "native", "":
	default:
		c.everywhere = true
	}
	return c, nil
}

// conversion says how git treats one path on checkout.
type conversion int

const (
	// asStored: the work tree gets the stored bytes.
	asStored conversion = iota
	// converted: git itself changes the bytes (line endings, encoding, ident).
	converted
	// filtered: a configured filter program produces the bytes.
	filtered
)

// classify decides from a path's attributes. It errs on the side of
// "converted": a wrong "converted" costs one hashing of the file, a wrong
// "asStored" would let two different files pass for the same one.
func (c *checkout) classify(attrs map[string]string) conversion {
	given := func(name string) bool {
		v := attrs[name]
		return v != "" && v != "unspecified" && v != "unset"
	}
	// check-attr prints "set" both for a bare `filter` and for `filter=set`,
	// so the value is looked up as a driver name whatever it is.
	if c.drivers[attrs["filter"]] {
		return filtered
	}
	if c.everywhere || given("ident") || given("working-tree-encoding") {
		return converted
	}
	// The old spelling of text and eol. Rare; not worth telling its values apart.
	if v := attrs["crlf"]; v != "" && v != "unspecified" {
		return converted
	}
	switch attrs["eol"] {
	case "", "unspecified", "unset", "lf":
		return asStored
	}
	return converted
}

// conversions asks git for the attributes of paths and returns the paths git
// does not write out as stored. git is run in dir with the given leading
// arguments and environment; cached makes it read .gitattributes files from
// the index instead of the work tree.
func (c *checkout) conversions(dir string, env, lead []string, cached bool, paths []string) (map[string]conversion, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	var in bytes.Buffer
	for _, p := range paths {
		in.WriteString(p)
		in.WriteByte(0)
	}
	args := append(append([]string{}, lead...), "check-attr", "-z", "--stdin")
	if cached {
		args = append(args, "--cached")
	}
	args = append(args, convertAttrs...)
	out, err := gitx.RunInput(dir, env, in.Bytes(), args...)
	if err != nil {
		return nil, err
	}
	// "<path> NUL <attribute> NUL <value> NUL", one triple per path and
	// attribute, all attributes of a path together.
	fields := bytes.Split(out, []byte{0})
	if n := len(fields); n > 0 && len(fields[n-1]) == 0 {
		fields = fields[:n-1]
	}
	if len(fields) != len(paths)*len(convertAttrs)*3 {
		return nil, fmt.Errorf("git check-attr: %d fields for %d paths", len(fields), len(paths))
	}
	found := map[string]conversion{}
	attrs := make(map[string]string, len(convertAttrs))
	for i, p := range paths {
		clear(attrs)
		for k := range convertAttrs {
			f := fields[(i*len(convertAttrs)+k)*3:]
			if string(f[0]) != p {
				return nil, fmt.Errorf("git check-attr: answer for %q where %q was asked", f[0], p)
			}
			attrs[string(f[1])] = string(f[2])
		}
		if kind := c.classify(attrs); kind != asStored {
			found[p] = kind
		}
	}
	return found, nil
}

// unknownID is the id of a file whose bytes cannot be known without running
// a filter program. It equals no real id, so nothing recorded ever matches
// such a file.
func unknownID(stored string) string { return "filtered:" + stored }

// checkedOutIDs replaces, in the entries of rev's tree, the stored id of
// every file a checkout would convert by the id of the bytes that checkout
// would write. git does the converting: the files are written to a temporary
// directory from a temporary index, with the attributes of rev itself and
// not those of whatever is checked out.
//
// A file that a filter program would produce gets an id that matches nothing:
// planning never runs programs on content it is only asked about.
func checkedOutIDs(root, rev, format string, entries []Entry) error {
	var files []string
	at := map[string]int{}
	for i, e := range entries {
		if e.Mode == gitx.ModeFile || e.Mode == gitx.ModeExec {
			files = append(files, e.Path)
			at[e.Path] = i
		}
	}
	if len(files) == 0 {
		return nil
	}
	co, err := readCheckout(root)
	if err != nil {
		return err
	}
	out, err := gitx.Run(root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	gitDir := strings.TrimRight(string(out), "\r\n")
	tmp, err := os.MkdirTemp("", "dejamo-tree-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// An empty work tree: git then takes every .gitattributes file from the
	// index, which holds rev.
	workTree, written := filepath.Join(tmp, "wt"), filepath.Join(tmp, "out")
	for _, d := range []string{workTree, written} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
	}
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	lead := []string{"--git-dir=" + gitDir, "--work-tree=" + workTree, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "core.splitIndex=false"}
	if _, err := gitx.RunEnv(workTree, env, append(append([]string{}, lead...), "read-tree", rev)...); err != nil {
		return err
	}
	conv, err := co.conversions(workTree, env, lead, true, files)
	if err != nil {
		return err
	}
	var in bytes.Buffer
	var write []string
	for _, p := range files { // in tree order, for a stable command
		switch conv[p] {
		case filtered:
			e := &entries[at[p]]
			e.ID = unknownID(e.ID)
		case converted:
			write = append(write, p)
			in.WriteString(p)
			in.WriteByte(0)
		}
	}
	if len(write) == 0 {
		return nil
	}
	checkoutIndex := append(append([]string{}, lead...), "checkout-index", "-z", "--stdin", "--prefix="+written+string(filepath.Separator))
	if _, err := gitx.RunInput(workTree, env, in.Bytes(), checkoutIndex...); err != nil {
		return err
	}
	ids, err := hashFiles(format, written, write)
	if err != nil {
		return err
	}
	for i, p := range write {
		entries[at[p]].ID = ids[i]
	}
	return nil
}

// hashFiles returns the git blob ids of the bytes of the regular files at
// the given paths below root.
func hashFiles(format, root string, paths []string) ([]string, error) {
	ids := make([]string, len(paths))
	errs := make([]error, len(paths))
	var wg sync.WaitGroup
	next := make(chan int, 256)
	workers := fsx.Workers
	if workers > len(paths) {
		workers = len(paths)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				ids[i], errs[i] = gitx.BlobIDFile(format, filepath.Join(root, filepath.FromSlash(paths[i])))
			}
		}()
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", paths[i], err)
		}
	}
	return ids, nil
}
