package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maskjelly/dejamo/internal/config"
	"github.com/maskjelly/dejamo/internal/fsx"
)

// Tools.
//
// A check's result depends on the programs that produced it: a test that
// passes on one version of a runtime says little about the next version. So
// the identity of the programs a command names is part of its key, and a new
// version of one of them runs the commands that use it again.
//
// dejamo finds those programs without running anything, because the command
// lines come from the change being checked. It takes the first word of each
// simple command, looks it up on PATH and hashes the file it finds. A script
// names its interpreter in its first line, and the interpreter is hashed too.
// The operating system's standard utilities and shells are left out: like
// the kernel and the C library they belong to the platform, which a key
// names only by operating system and CPU type.
//
// That is all dejamo sees. A program started by another program is not found
// this way; the configuration's toolchain list names the ones that matter.

// platformTools are never part of a key unless the configuration lists them:
// shell builtins and keywords, shells, and the standard utilities every
// system has.
var platformTools = func() map[string]bool {
	m := map[string]bool{}
	for _, list := range []string{
		// shell builtins and keywords
		". : [ [[ alias bg break builtin case cd command continue declare do done echo elif else esac eval exec exit export false fg fi for function getopts hash if in jobs kill let local printf pwd read readonly return select set shift source test then time times trap true type typeset ulimit umask unalias unset until wait while",
		// shells
		"sh bash dash zsh ksh ash busybox",
		// standard utilities
		"awk base64 basename bzip2 cat chmod chown cmp comm cp cut date dd df diff dirname du egrep env expr fgrep find fold gawk grep gunzip gzip head hostname id install join ln ls md5sum mkdir mkfifo mktemp mv nice nl nohup od paste printenv readlink realpath rev rm rmdir sed seq setsid sha1sum sha256sum sha512sum shasum shuf sleep sort stat stdbuf tac tail tar tee timeout touch tr tty uname uniq unzip wc which whoami xargs xz yes zcat zip zstd",
		// fetching and version control: what they bring in is what matters
		"curl wget git",
	} {
		for _, name := range strings.Fields(list) {
			m[name] = true
		}
	}
	return m
}()

// wrappers start the program named after their own options.
var wrappers = map[string]bool{"env": true, "nice": true, "nohup": true, "timeout": true, "xargs": true, "stdbuf": true, "setsid": true, "exec": true, "command": true, "time": true, "builtin": true}

// compound commands whose first words are not programs.
var notCommands = map[string]bool{"for": true, "case": true, "function": true, "select": true, "[[": true}

// leaders come before a command without being one.
var leaders = map[string]bool{"!": true, "{": true, "}": true, "if": true, "then": true, "elif": true, "else": true, "while": true, "until": true, "do": true}

type word struct {
	text  string
	plain bool // holds no expansion: the text is what the shell will see
}

// commandNames returns the programs a shell command line names: the first
// word of each of its simple commands, after variable assignments and words
// such as "env" or "exec" that only start another program. A name the shell
// would compute is left out, since nobody can say what it will be.
func commandNames(line string) []string {
	var names []string
	seen := map[string]bool{}
	for _, cmd := range simpleCommands(line) {
		if name := programOf(cmd); name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

func programOf(cmd []word) string {
	i := 0
	skipOptions := func() {
		for i < len(cmd) && (strings.HasPrefix(cmd[i].text, "-") || isAssignment(cmd[i].text) || isNumber(cmd[i].text)) {
			i++
		}
	}
	for i < len(cmd) {
		w := cmd[i]
		switch {
		case isAssignment(w.text) || w.plain && leaders[w.text]:
			i++
		case w.plain && wrappers[w.text]:
			i++
			skipOptions()
		default:
			if !w.plain || notCommands[w.text] {
				return ""
			}
			return w.text
		}
	}
	return ""
}

// isAssignment reports whether a word has the form NAME=value.
func isAssignment(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := s[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// isNumber reports whether a word is a number or a duration such as 30s:
// the argument of a wrapper's option, never a program.
func isNumber(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && c != '.' && !(i == len(s)-1 && strings.IndexByte("smhd", c) >= 0) {
			return false
		}
	}
	return true
}

// simpleCommands splits a shell command line into its simple commands, each
// a list of words. It follows the shell's quoting rules and treats every
// operator that starts a new command as a boundary, the parentheses of a
// subshell or a command substitution included. Redirections are dropped.
func simpleCommands(line string) [][]word {
	var cmds [][]word
	var cmd []word
	var cur strings.Builder
	started, plain := false, true
	dropNext := false // the next word is the target of a redirection
	endWord := func() {
		if started {
			if dropNext {
				dropNext = false
			} else {
				cmd = append(cmd, word{cur.String(), plain})
			}
		}
		cur.Reset()
		started, plain = false, true
	}
	endCommand := func() {
		endWord()
		dropNext = false
		if len(cmd) > 0 {
			cmds = append(cmds, cmd)
		}
		cmd = nil
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch c {
		case '\'':
			started = true
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				cur.WriteString(line[i+1:])
				i = len(line)
				break
			}
			cur.WriteString(line[i+1 : i+1+end])
			i += end + 1
		case '"':
			started = true
			for i++; i < len(line) && line[i] != '"'; i++ {
				switch {
				case line[i] == '\\' && i+1 < len(line) && strings.IndexByte("\"\\$`\n", line[i+1]) >= 0:
					i++
					if line[i] != '\n' {
						cur.WriteByte(line[i])
					}
				case line[i] == '$' || line[i] == '`':
					plain = false
					cur.WriteByte(line[i])
				default:
					cur.WriteByte(line[i])
				}
			}
		case '\\':
			if i+1 < len(line) {
				i++
				if line[i] != '\n' { // a backslash before a newline joins two lines
					started = true
					cur.WriteByte(line[i])
				}
			}
		case ' ', '\t':
			endWord()
		case '\n', ';', '&', '|', '(', ')', '`':
			if c == '&' && i > 0 && (line[i-1] == '>' || line[i-1] == '<') {
				break // 2>&1: part of a redirection, already being dropped
			}
			endCommand()
		case '<', '>':
			// A number directly before the operator is a file descriptor.
			if started && plain && isNumber(cur.String()) {
				cur.Reset()
				started = false
			}
			endWord()
			for i+1 < len(line) && strings.IndexByte("<>&|-", line[i+1]) >= 0 {
				i++
			}
			dropNext = true
		case '#':
			if !started {
				// A comment runs to the end of the line.
				end := strings.IndexByte(line[i:], '\n')
				if end < 0 {
					i = len(line)
				} else {
					i += end - 1
				}
				break
			}
			cur.WriteByte(c)
		default:
			if c == '$' || c == '*' || c == '?' || c == '~' && !started {
				plain = false
			}
			started = true
			cur.WriteByte(c)
		}
	}
	endCommand()
	return cmds
}

// ToolsLine renders program identities on one line, so that one job of a
// workflow can tell the others what it planned with.
func ToolsLine(tools [][2]string) string {
	short := make([][2]string, len(tools))
	for i, t := range tools {
		short[i] = [2]string{t[0], shortID(t[1])}
	}
	b, _ := json.Marshal(short)
	return string(b)
}

func shortID(id string) string {
	if len(id) > 16 {
		return id[:16]
	}
	return id
}

// sameTools compares the programs another job planned with, as a ToolsLine,
// to this job's. Keys include the programs. A job with other programs would
// look results up, and store them, under keys the rest of the run never
// asks for, and the run would end with checks that seem not to have run.
// Saying so at the start is kinder.
func sameTools(line string, mine [][2]string) error {
	if line == "" {
		return nil
	}
	var theirs [][2]string
	if err := json.Unmarshal([]byte(line), &theirs); err != nil {
		return fmt.Errorf("--expect-tools wants the tools value that `dejamo plan --github-output` writes: %v", err)
	}
	// Compared by meaning, not by spelling: a workflow may hand the value on
	// with other spacing, and ids are compared as far as a ToolsLine has them.
	planned, here := map[string]string{}, map[string]string{}
	var names []string
	for _, t := range theirs {
		if _, twice := planned[t[0]]; !twice {
			names = append(names, t[0])
		}
		planned[t[0]] = shortID(t[1])
	}
	for _, t := range mine {
		here[t[0]] = shortID(t[1])
		if _, ok := planned[t[0]]; !ok {
			names = append(names, t[0])
		}
	}
	sort.Strings(names)
	var diffs []string
	for _, name := range names {
		a, inPlan := planned[name]
		b, isHere := here[name]
		switch {
		case inPlan && isHere && a == b:
		case !inPlan:
			diffs = append(diffs, fmt.Sprintf("  %s: here %s, not part of the plan", name, b))
		case !isHere:
			diffs = append(diffs, fmt.Sprintf("  %s: planned with %s, not found here", name, a))
		default:
			diffs = append(diffs, fmt.Sprintf("  %s: planned with %s, here %s", name, a, b))
		}
	}
	if len(diffs) == 0 {
		return nil
	}
	return fmt.Errorf("this job does not have the programs the run was planned with:\n%s\nResults are stored under keys that include the programs, so this job would not produce the results the plan is waiting for. This happens when the jobs of one run get different runner images or tool versions: start the workflow again, and pin exact versions if it keeps happening", strings.Join(diffs, "\n"))
}

// toolbox works out and remembers the identity of programs.
type toolbox struct {
	taskPath string   // PATH as tasks get it
	dirs     []string // the directories of PATH that are searched for programs
	hidden   []string // the directories of PATH inside the repository, which are not
	mu       sync.Mutex
	places   map[string]string   // program -> its file, links followed; "" when there is none
	ids      map[string]string   // program -> SHA-256 of its file; "" when there is none
	runs     map[string][]string // program -> the interpreters its file names
	lines    map[string][]string // command line -> the programs it names
	seen     map[string]string   // every identity handed out, for the report
	shadowed map[string]string   // program that only a hidden directory has -> that directory
	cache    *hashCache          // nil unless this is a developer's own machine
}

func newToolbox(root string, cache *hashCache) *toolbox {
	t := &toolbox{places: map[string]string{}, ids: map[string]string{}, runs: map[string][]string{}, lines: map[string][]string{}, seen: map[string]string{}, shadowed: map[string]string{}, cache: cache}
	t.taskPath, t.dirs, t.hidden = programDirs(root, os.Getenv("PATH"))
	return t
}

// programDirs splits PATH into what tasks get, where programs are searched,
// and the directories that are left out because they lie inside the
// repository.
//
// A task sees the repository through its view only. A directory of PATH
// inside the repository would let it run a program straight from the work
// tree: a file that is neither in the view, where reads are seen, nor
// outside the repository, where programs are part of the key. Nothing would
// tie the result to that file. So such directories are left out, for tasks
// and for the search here alike, and both find the same file under a name.
// A program of the repository is run by its path (./scripts/check), which
// leads into the view.
//
// A relative directory stays in what tasks get: it leads into the view from
// wherever the task stands. It cannot be searched ahead of time, and what a
// task runs from there it is seen reading.
func programDirs(root, path string) (forTasks string, search, hidden []string) {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	inside := func(p string) bool {
		return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
	}
	var keep []string
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			keep = append(keep, dir)
			continue
		}
		// By its name, or by where it leads.
		real, err := filepath.EvalSymlinks(dir)
		if inside(filepath.Clean(dir)) || err == nil && inside(real) {
			hidden = append(hidden, dir)
			continue
		}
		keep = append(keep, dir)
		search = append(search, dir)
	}
	return strings.Join(keep, string(os.PathListSeparator)), search, hidden
}

// identify returns name and identity of the given programs and of the
// interpreters they run under, sorted by name. A program of listed that
// PATH does not have is reported with the identity "-"; one of found is
// left out, since it comes from somewhere dejamo keys in another way: the
// installed dependencies.
func (t *toolbox) identify(listed, found []string) [][2]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]string{}
	var add func(name string, must bool, depth int)
	add = func(name string, must bool, depth int) {
		if _, done := out[name]; done || depth > 4 {
			return
		}
		if !must && (platformTools[filepath.Base(name)] || strings.Contains(name, "/") && !filepath.IsAbs(name)) {
			return
		}
		id, known := t.ids[name]
		if !known {
			id = ""
			if p := t.locate(name); p != "" {
				if sum, err := t.hash(p); err == nil {
					id = sum
					t.runs[name] = interpreters(p)
				}
			}
			t.ids[name] = id
		}
		if id == "" {
			if must {
				out[name] = "-"
			}
			return
		}
		out[name] = id
		for _, in := range t.runs[name] {
			add(in, false, depth+1)
		}
	}
	for _, name := range listed {
		add(name, true, 0)
	}
	for _, name := range found {
		add(name, false, 0)
	}
	pairs := make([][2]string, 0, len(out))
	for name, id := range out {
		pairs = append(pairs, [2]string{name, id})
		t.seen[name] = id
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	return pairs
}

// missing reports whether name is a program that PATH should have and does
// not: something the dependencies will bring.
func (t *toolbox) missing(name string) bool {
	if platformTools[name] || strings.Contains(name, "/") {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.locate(name) == ""
}

// shadows returns the programs that commands name and that PATH has only in
// a directory inside the repository, each with that directory.
func (t *toolbox) shadows() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]string, len(t.shadowed))
	for name, dir := range t.shadowed {
		out[name] = dir
	}
	return out
}

// locate returns the file a program name stands for, with symbolic links
// followed, or "" when there is none. The caller holds the lock.
func (t *toolbox) locate(name string) string {
	if p, known := t.places[name]; known {
		return p
	}
	p := ""
	switch {
	case filepath.IsAbs(name):
		p = programFile(name, false)
	case !strings.Contains(name, "/"):
		for _, dir := range t.dirs {
			if p = programFile(filepath.Join(dir, name), true); p != "" {
				break
			}
		}
		for _, dir := range t.hidden {
			if p == "" && programFile(filepath.Join(dir, name), true) != "" {
				t.shadowed[name] = dir
				break
			}
		}
	}
	t.places[name] = p
	return p
}

// programFile returns path with symbolic links followed if it is a regular
// file, and with mustRun one that may be executed; otherwise "".
func programFile(path string, mustRun bool) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	fi, err := os.Stat(real)
	if err != nil || !fi.Mode().IsRegular() || mustRun && fi.Mode()&0o111 == 0 {
		return ""
	}
	return real
}

// namesIn is commandNames with a memory: split tasks repeat one command line
// with different files.
func (t *toolbox) namesIn(line string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	names, ok := t.lines[line]
	if !ok {
		names = commandNames(line)
		t.lines[line] = names
	}
	return names
}

// all returns every identity handed out so far, sorted by name.
func (t *toolbox) all() [][2]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	pairs := make([][2]string, 0, len(t.seen))
	for name, id := range t.seen {
		pairs = append(pairs, [2]string{name, id})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	return pairs
}

func (t *toolbox) hash(path string) (string, error) {
	if t.cache != nil {
		return t.cache.hash(path)
	}
	return hashFile(path)
}

// interpreters returns what the first line of a script asks to be run with:
// the program after "#!", or the one "env" is asked to find. A file that is
// not a script has none.
func interpreters(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	head := make([]byte, 256)
	n, _ := bufio.NewReader(f).Read(head)
	line := string(head[:n])
	if !strings.HasPrefix(line, "#!") {
		return nil
	}
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	fields := strings.Fields(line[2:])
	if len(fields) == 0 {
		return nil
	}
	if filepath.Base(fields[0]) != "env" {
		return []string{fields[0]}
	}
	for _, f := range fields[1:] {
		if strings.HasPrefix(f, "-") || isAssignment(f) {
			continue
		}
		return []string{f}
	}
	return nil
}

// nodeRunners start programs that Node.js runs.
var nodeRunners = map[string]bool{"npm": true, "npx": true, "pnpm": true, "pnpx": true, "yarn": true, "yarnpkg": true, "corepack": true}

// programs returns the programs a command line is keyed on: the ones it
// names and, where they give it away, the runtime behind them.
//
// What a package manager installs into node_modules is run by Node.js, but
// the scripts and launchers that say so are not there yet when a run is
// planned. So a command that names a Node.js package manager, or a program
// that PATH does not have and node_modules will, is keyed on node as well.
func (e *engine) programs(line string) []string {
	names := e.tools.namesIn(line)
	if !e.mountNames["node_modules"] {
		return names
	}
	for _, name := range names {
		if nodeRunners[name] || e.tools.missing(name) {
			return append(names[:len(names):len(names)], "node")
		}
	}
	return names
}

// envPrograms returns the programs every task is keyed on besides those of
// its own command: the ones behind the setup command, which decide what gets
// installed.
func (e *engine) envPrograms() []string {
	if e.cfg.Setup == nil {
		return nil
	}
	return e.programs(e.cfg.Setup.Run)
}

// toolsFor returns the program identities in the key of one command.
func (e *engine) toolsFor(inst config.Instance) [][2]string {
	if inst.Portable {
		// A portable result counts on every platform, where the same tools
		// are different files.
		return [][2]string{}
	}
	return e.tools.identify(e.cfg.Toolchain, append(e.envPrograms(), e.programs(inst.Run)...))
}

// hashCache remembers the hash of program files between runs, keyed by what
// the file system says about each file. Hashing a runtime of a hundred
// megabytes takes longer than everything else a run does when nothing has
// changed. It is used only at stage local: what a shared stage vouches for
// is never taken from a file an earlier job could have written.
type hashCache struct {
	path    string
	once    sync.Once
	entries map[string]hashEntry
	dirty   bool
}

type hashEntry struct {
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Ctime int64  `json:"ctime"`
	Dev   uint64 `json:"dev"`
	Ino   uint64 `json:"ino"`
	Sum   string `json:"sha256"`
	At    int64  `json:"at"` // when the file was hashed
}

// atRest is how long before it was hashed a file must have been changed
// last for its entry to be believed.
//
// A file's times are only as fine as the clock of its file system, which on
// Linux moves every few milliseconds and on some file systems every second
// or two. A file changed twice within one step of that clock looks the same
// after the second change as after the first. So what was hashed that soon
// after a change is hashed again next time.
const atRest = 2 * time.Second

func (c *hashCache) hash(path string) (string, error) {
	c.once.Do(func() {
		c.entries = map[string]hashEntry{}
		if data, err := os.ReadFile(c.path); err == nil {
			json.Unmarshal(data, &c.entries)
		}
	})
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	id := fsx.Identify(fi)
	now := hashEntry{Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Ctime: fsx.Ctime(fi).UnixNano(), Dev: id.Dev, Ino: id.Ino}
	if old, ok := c.entries[path]; ok {
		sum, at := old.Sum, old.At
		old.Sum, old.At = "", 0
		if old == now && len(sum) == 64 && at-max(now.Mtime, now.Ctime) >= int64(atRest) {
			return sum, nil
		}
	}
	now.At = time.Now().UnixNano()
	sum, err := hashFile(path)
	if err != nil {
		return "", err
	}
	now.Sum = sum
	c.entries[path] = now
	c.dirty = true
	return sum, nil
}

// save writes the cache back when it has learned something.
func (c *hashCache) save() {
	if c == nil || !c.dirty {
		return
	}
	data, err := json.Marshal(c.entries)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".tools-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		os.Remove(tmp.Name())
	}
}
