package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/fsx"
)

func TestCommandNames(t *testing.T) {
	tests := []struct {
		line string
		want []string
	}{
		{"go test ./...", []string{"go"}},
		{"FOO=1 BAR=2 node x.js", []string{"node"}},
		{"env NODE_ENV=test pnpm vitest run", []string{"pnpm"}},
		{"cd pkg && pnpm test", []string{"cd", "pnpm"}},
		{"a | b || c && d; e & f", []string{"a", "b", "c", "d", "e", "f"}},
		{"timeout -k 5 30s go vet ./...", []string{"go"}},
		{"nice -n 10 make", []string{"make"}},
		{"exec node x", []string{"node"}},
		{"time -p go build", []string{"go"}},
		{"echo $(node -v) > out.txt 2>&1", []string{"echo", "node"}},
		{"echo `go env GOROOT`", []string{"echo", "go"}},
		{`"my tool" --x`, []string{"my tool"}},
		{"'quoted' arg", []string{"quoted"}},
		{"$TOOL run", nil},
		{"${TOOL} run", nil},
		{"./scripts/test.sh", []string{"./scripts/test.sh"}},
		{"cmd > out.txt", []string{"cmd"}},
		{"cmd 2>/dev/null", []string{"cmd"}},
		{"cmd < in.txt", []string{"cmd"}},
		{"cmd >> log 2>&1", []string{"cmd"}},
		{">out.txt cmd", []string{"cmd"}},
		{"# comment only", nil},
		{"node a # trailing", []string{"node"}},
		{"node a#not-a-comment", []string{"node"}},
		{"go test \\\n  ./...", []string{"go"}},
		{"go vet ./...\nnode test.js\n", []string{"go", "node"}},
		{"VAR=x", nil},
		{"xargs -n1 node", []string{"node"}},
		{"go test; go vet", []string{"go"}}, // each name once
		{"", nil},
	}
	for _, tt := range tests {
		got := commandNames(tt.line)
		if len(got) == 0 && len(tt.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("commandNames(%q) = %q, want %q", tt.line, got, tt.want)
		}
	}
}

// Compound commands are split at their operators only, so their keywords
// "fi", "done" and "esac" come out as programs and the test of an "if" (here
// "[") is one too. Those names are shell keywords or platform tools, which
// identify leaves out, so the approximation costs nothing. The tests assert
// what matters: the real programs are found and the leading keywords are not.
func TestCommandNamesCompound(t *testing.T) {
	tests := []struct {
		line    string
		want    []string
		notWant []string
	}{
		{"if [ -f x ]; then node a; else go b; fi", []string{"node", "go"}, []string{"if", "then", "else", "x", "a", "b"}},
		{"for f in a b; do go vet $f; done", []string{"go"}, []string{"for", "f", "a", "b", "in"}},
		{"while true; do node poll.js; done", []string{"node"}, []string{"while", "do"}},
		{"! go vet ./...", []string{"go"}, []string{"!"}},
		{"{ node a; go b; }", []string{"node", "go"}, []string{"{", "}"}},
		{"(cd sub && make)", []string{"cd", "make"}, nil},
	}
	for _, tt := range tests {
		got := commandNames(tt.line)
		for _, w := range tt.want {
			if !slices.Contains(got, w) {
				t.Errorf("commandNames(%q) = %q, want it to contain %q", tt.line, got, w)
			}
		}
		for _, w := range tt.notWant {
			if slices.Contains(got, w) {
				t.Errorf("commandNames(%q) = %q, must not contain %q", tt.line, got, w)
			}
		}
		t.Logf("commandNames(%q) = %q", tt.line, got)
	}
}

// Knowingly approximate: here-documents are not recognised, so the lines of
// the document are read as commands, and a "case" pattern followed by ")"
// ends a command, so the body after it is found but "esac" comes out too.
// These record what the function does today; they are not a promise.
func TestCommandNamesApproximate(t *testing.T) {
	heredoc := commandNames("cat <<EOF\nnode x\nEOF\n")
	if !slices.Contains(heredoc, "cat") {
		t.Errorf("here-document: %q, want cat", heredoc)
	}
	t.Logf("here-document: %q (the document's lines are taken as commands)", heredoc)

	cs := commandNames("case $x in a) node x;; *) go y;; esac")
	if !slices.Contains(cs, "node") || !slices.Contains(cs, "go") || slices.Contains(cs, "case") {
		t.Errorf("case: %q, want node and go, not case", cs)
	}
	t.Logf("case: %q", cs)
}

func TestCommandNamesUnterminatedQuotes(t *testing.T) {
	for _, line := range []string{`echo "abc`, `'abc`, `node "a\`, `x \`, `go $(`, "`", `"`, `'`, `\`, `2>`, `>`, `&&`, `|`} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("commandNames(%q) panicked: %v", line, r)
				}
			}()
			commandNames(line)
		}()
	}
	if got := commandNames(`node "unterminated`); !reflect.DeepEqual(got, []string{"node"}) {
		t.Errorf("unterminated double quote: %q, want [node]", got)
	}
}

func TestIsAssignment(t *testing.T) {
	tests := map[string]bool{
		"A=1": true, "_x=": true, "a1=2": true, "A=b=c": true, "NODE_ENV=test": true,
		"1a=2": false, "=x": false, "noeq": false, "a-b=1": false, "": false, "a.b=1": false, "--x=1": false,
	}
	for s, want := range tests {
		if got := isAssignment(s); got != want {
			t.Errorf("isAssignment(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestIsNumber(t *testing.T) {
	tests := map[string]bool{
		"30": true, "30s": true, "1.5m": true, "10d": true, "2h": true, "0": true,
		"": false, "s": false, "3x": false, "-1": false, "5ss": false, "1h2": false, "go": false, ".5": false,
	}
	for s, want := range tests {
		if got := isNumber(s); got != want {
			t.Errorf("isNumber(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestInterpreters(t *testing.T) {
	dir := t.TempDir()
	long := "#!" + strings.Repeat("a", 1<<20)
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"sh", "#!/bin/sh\necho hi\n", []string{"/bin/sh"}},
		{"env", "#!/usr/bin/env node\n", []string{"node"}},
		{"env-S", "#!/usr/bin/env -S node --flag\n", []string{"node"}},
		{"env-assign", "#!/usr/bin/env FOO=1 python3\n", []string{"python3"}},
		{"space", "#! /usr/bin/python3 -u\n", []string{"/usr/bin/python3"}},
		{"no-newline", "#!/bin/bash", []string{"/bin/bash"}},
		{"env-only", "#!/usr/bin/env\n", nil},
		{"bare", "#!\n", nil},
		{"binary", "\x7fELF\x02\x01\x01\x00\x00\x00#!/bin/sh\n", nil},
		{"empty", "", nil},
	}
	for _, tt := range tests {
		p := filepath.Join(dir, tt.name)
		if err := os.WriteFile(p, []byte(tt.content), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := interpreters(p); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: interpreters = %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := interpreters(filepath.Join(dir, "missing")); got != nil {
		t.Errorf("missing file: %q", got)
	}
	// A first line of a megabyte: only its start is read.
	p := filepath.Join(dir, "long")
	if err := os.WriteFile(p, []byte(long), 0o755); err != nil {
		t.Fatal(err)
	}
	got := interpreters(p)
	if len(got) != 1 || len(got[0]) > 256 || !strings.HasPrefix(got[0], "aaa") {
		t.Errorf("long first line: got %d names, first %d bytes", len(got), len(strings.Join(got, "")))
	}
}

// toolDir creates an empty directory for programs and makes it the whole
// PATH.
func privatePath(t *testing.T, dirs ...string) {
	t.Helper()
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func exe(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func idsOf(pairs [][2]string) map[string]string {
	m := map[string]string{}
	for _, p := range pairs {
		m[p[0]] = p[1]
	}
	return m
}

func TestIdentifyMissingPrograms(t *testing.T) {
	bin := realDir(t)
	privatePath(t, bin)
	tb := newToolbox(realDir(t), nil)
	got := idsOf(tb.identify([]string{"nosuchlisted"}, []string{"nosuchfound"}))
	if got["nosuchlisted"] != "-" {
		t.Errorf("listed missing program: id %q, want -", got["nosuchlisted"])
	}
	if _, ok := got["nosuchfound"]; ok {
		t.Errorf("found-only missing program is reported: %v", got)
	}
	if len(got) != 1 {
		t.Errorf("identify = %v", got)
	}
}

func TestIdentifyFollowsInterpreter(t *testing.T) {
	bin := realDir(t)
	privatePath(t, bin)
	tool := exe(t, bin, "tool", "#!/usr/bin/env runtime\nprint 1\n")
	rt := exe(t, bin, "runtime", "#!/bin/sh\necho runtime\n")
	tb := newToolbox(realDir(t), nil)
	got := idsOf(tb.identify(nil, []string{"tool"}))
	wantTool, _ := hashFile(tool)
	wantRT, _ := hashFile(rt)
	if got["tool"] != wantTool || got["runtime"] != wantRT {
		t.Errorf("identify = %v, want tool=%s runtime=%s", got, wantTool, wantRT)
	}
	if len(got) != 2 {
		t.Errorf("identify = %v, want only tool and runtime (/bin/sh is the platform's)", got)
	}
	// identify's result is sorted by name.
	pairs := tb.identify(nil, []string{"tool"})
	if !slices.IsSortedFunc(pairs, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) }) {
		t.Errorf("not sorted: %v", pairs)
	}
}

func TestIdentifyInterpreterLoopsAndDepth(t *testing.T) {
	bin := realDir(t)
	privatePath(t, bin)
	exe(t, bin, "loopa", "#!/usr/bin/env loopb\n")
	exe(t, bin, "loopb", "#!/usr/bin/env loopa\n")
	for i := 0; i < 8; i++ {
		exe(t, bin, "chain"+string(rune('0'+i)), "#!/usr/bin/env chain"+string(rune('0'+i+1))+"\n")
	}
	tb := newToolbox(realDir(t), nil)
	done := make(chan [][2]string, 1)
	go func() { done <- tb.identify(nil, []string{"loopa", "chain0"}) }()
	var pairs [][2]string
	select {
	case pairs = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("identify does not return for a loop of interpreters")
	}
	got := idsOf(pairs)
	if got["loopa"] == "" || got["loopb"] == "" {
		t.Errorf("loop: %v", got)
	}
	if got["chain0"] == "" || got["chain1"] == "" {
		t.Errorf("chain start missing: %v", got)
	}
	if _, ok := got["chain7"]; ok {
		t.Errorf("chain followed beyond the depth limit: %v", got)
	}
	t.Logf("chain of 8 interpreters: %d identified", len(got)-2)
}

func TestIdentifyPlatformTools(t *testing.T) {
	bin := realDir(t)
	privatePath(t, bin)
	for _, name := range []string{"sh", "cat", "git"} {
		exe(t, bin, name, "#!/bin/sh\n# "+name+"\n")
	}
	tb := newToolbox(realDir(t), nil)
	if got := tb.identify(nil, []string{"sh", "cat", "git"}); len(got) != 0 {
		t.Errorf("found-only platform tools reported: %v", got)
	}
	got := idsOf(tb.identify([]string{"sh", "cat", "git"}, nil))
	for _, name := range []string{"sh", "cat", "git"} {
		want, _ := hashFile(filepath.Join(bin, name))
		if got[name] != want {
			t.Errorf("listed %s: id %q, want %q", name, got[name], want)
		}
	}
}

func TestIdentifyLeavesOutProgramsInsideTheRepository(t *testing.T) {
	root := realDir(t)
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe(t, bin, "repotool", "#!/bin/sh\n")
	privatePath(t, bin)
	tb := newToolbox(root, nil)
	got := idsOf(tb.identify(nil, []string{"repotool"}))
	if len(got) != 0 {
		t.Errorf("program inside the repository is keyed: %v", got)
	}
	// Listed, it is reported as not found: tasks do not search a directory
	// of PATH that lies inside the repository, so neither does the key.
	got = idsOf(tb.identify([]string{"repotool"}, nil))
	if got["repotool"] != "-" {
		t.Errorf("listed program inside the repository: %v", got)
	}
	if !tb.missing("repotool") {
		t.Errorf("a program that only a repository directory has counts as found")
	}
	if dir := tb.shadows()["repotool"]; dir != bin {
		t.Errorf("shadows = %v, want repotool in %s", tb.shadows(), bin)
	}
	if strings.Contains(tb.taskPath, bin) {
		t.Errorf("tasks get PATH %q, which leads into the repository", tb.taskPath)
	}
	// The root may be given through a symbolic link.
	link := filepath.Join(realDir(t), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if got := newToolbox(link, nil).identify(nil, []string{"repotool"}); len(got) != 0 {
		t.Errorf("root given through a link: program inside it is keyed: %v", got)
	}
}

func TestIdentifySymlinkHashesTarget(t *testing.T) {
	bin := realDir(t)
	elsewhere := realDir(t)
	target := exe(t, elsewhere, "real-tool", "#!/bin/sh\necho real\n")
	if err := os.Symlink(target, filepath.Join(bin, "linked")); err != nil {
		t.Fatal(err)
	}
	privatePath(t, bin)
	want, err := hashFile(target)
	if err != nil {
		t.Fatal(err)
	}
	got := idsOf(newToolbox(realDir(t), nil).identify(nil, []string{"linked"}))
	if got["linked"] != want {
		t.Errorf("symlinked program: %q, want the target's %q", got["linked"], want)
	}
}

func TestHashCache(t *testing.T) {
	dir := realDir(t)
	p := exe(t, dir, "prog", "#!/bin/sh\necho one\n")
	cachePath := filepath.Join(realDir(t), "sub", "tools.json")
	c := &hashCache{path: cachePath}
	sum1, err := c.hash(p)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := hashFile(p); sum1 != want {
		t.Fatalf("first hash %q, want %q", sum1, want)
	}
	sum2, err := c.hash(p)
	if err != nil || sum2 != sum1 {
		t.Fatalf("second hash: %q, %v", sum2, err)
	}

	// A file hashed right after it was written is hashed again the next
	// time: its times may not show a change made a moment later.
	if c.entries[p].At == 0 {
		t.Fatalf("the entry does not say when the file was hashed: %+v", c.entries[p])
	}
	soon := c.entries[p]
	soon.Sum = strings.Repeat("ef", 32)
	c.entries[p] = soon
	if got, err := c.hash(p); err != nil || got != sum1 {
		t.Errorf("file hashed within moments of its last change: %q, %v; want it hashed again", got, err)
	}
	// rested is the moment by which a file counts as having been at rest.
	rested := time.Now().Add(time.Hour).UnixNano()

	// An unchanged file is not read again. Changing its permissions to
	// prove that cannot work: chmod changes the file's ctime, which the
	// entry includes. So the entry is given a sum the file does not have,
	// and the file is made unreadable after its entry is recorded with the
	// new ctime.
	if os.Geteuid() != 0 {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o755) })
		if _, err := c.hash(p); err == nil {
			t.Errorf("permissions changed (ctime moved) yet the cached sum was used")
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		id := fsx.Identify(fi)
		fake := strings.Repeat("ab", 32)
		c.entries[p] = hashEntry{Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Ctime: fsx.Ctime(fi).UnixNano(), Dev: id.Dev, Ino: id.Ino, Sum: fake, At: rested}
		if got, err := c.hash(p); err != nil || got != fake {
			t.Errorf("unchanged unreadable file: %q, %v; want the cached sum without reading", got, err)
		}
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Log("running as root: the unreadable-file part is skipped")
	}

	// Same size, other content and modification time: hashed again.
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho two\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	sum3, err := c.hash(p)
	if err != nil {
		t.Fatal(err)
	}
	want3, _ := hashFile(p)
	if sum3 == sum1 || sum3 != want3 {
		t.Errorf("changed file: %q, want %q", sum3, want3)
	}

	// save and a new cache on the same path: entries are reused. The entry
	// is given a sum of its own so that reuse is visible.
	fake := strings.Repeat("cd", 32)
	e := c.entries[p]
	e.Sum = fake
	e.At = time.Now().Add(2 * time.Hour).UnixNano() // the file's time was set an hour ahead
	c.entries[p] = e
	c.dirty = true
	c.save()
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("save wrote nothing: %v", err)
	}
	c2 := &hashCache{path: cachePath}
	if got, err := c2.hash(p); err != nil || got != fake {
		t.Errorf("new cache on the saved file: %q, %v; want the saved sum", got, err)
	}
	if c2.dirty {
		t.Errorf("a cache that learned nothing is dirty")
	}
	// Leftover temporary files: none.
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(cachePath), ".tools-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	// A damaged cache file is ignored.
	if err := os.WriteFile(cachePath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := (&hashCache{path: cachePath}).hash(p); err != nil || got != want3 {
		t.Errorf("damaged cache file: %q, %v", got, err)
	}
}

func TestSameTools(t *testing.T) {
	a := strings.Repeat("a", 64)
	b := strings.Repeat("b", 64)
	mine := [][2]string{{"mytool", a}, {"node", b}}

	if err := sameTools(ToolsLine(mine), mine); err != nil {
		t.Errorf("equal lists: %v", err)
	}
	if err := sameTools("", mine); err != nil {
		t.Errorf("empty expectation: %v", err)
	}

	err := sameTools(ToolsLine([][2]string{{"mytool", b}, {"node", b}}), mine)
	if err == nil || !strings.Contains(err.Error(), "mytool") || !strings.Contains(err.Error(), a[:16]) || !strings.Contains(err.Error(), b[:16]) {
		t.Errorf("different id: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "node:") {
		t.Errorf("names a program that does not differ: %v", err)
	}

	err = sameTools(ToolsLine([][2]string{{"mytool", a}}), mine)
	if err == nil || !strings.Contains(err.Error(), "node") || !strings.Contains(err.Error(), "not part of the plan") {
		t.Errorf("program only here: %v", err)
	}
	err = sameTools(ToolsLine(append(mine, [2]string{"python3", a})), mine)
	if err == nil || !strings.Contains(err.Error(), "python3") || !strings.Contains(err.Error(), "not found here") {
		t.Errorf("program only in the plan: %v", err)
	}

	err = sameTools("{nope", mine)
	if err == nil || !strings.Contains(err.Error(), "--expect-tools") {
		t.Errorf("malformed: %v", err)
	}

	// ToolsLine shortens ids and keeps "-" as it is.
	line := ToolsLine([][2]string{{"x", a}, {"y", "-"}})
	var back [][2]string
	if err := json.Unmarshal([]byte(line), &back); err != nil {
		t.Fatal(err)
	}
	if back[0][1] != a[:16] || back[1][1] != "-" {
		t.Errorf("ToolsLine = %s", line)
	}
}

// The value passes through a workflow's outputs, where an expression such as
// toJSON(fromJSON(...)) re-renders it with other spacing. The same programs
// written differently are the same programs.
func TestSameToolsIgnoresFormatting(t *testing.T) {
	a := strings.Repeat("a", 64)
	mine := [][2]string{{"mytool", a}}
	line := "[\n  [\n    \"mytool\",\n    \"" + a[:16] + "\"\n  ]\n]"
	if err := sameTools(line, mine); err != nil {
		t.Errorf("same programs, other spacing: %v", err)
	}
	// Whole ids, as the JSON report has them, name the same programs too.
	if err := sameTools(`[["mytool","`+a+`"]]`, mine); err != nil {
		t.Errorf("same programs, whole ids: %v", err)
	}
	if err := sameTools(`[["mytool","`+strings.Repeat("b", 64)+`"]]`, mine); err == nil {
		t.Error("another program under the same name was taken for the same")
	}
}
