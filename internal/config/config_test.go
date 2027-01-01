package config

import (
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mustParse(t *testing.T, src string) *File {
	t.Helper()
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse(%s): %v", src, err)
	}
	return f
}

func TestTaskStringAndObject(t *testing.T) {
	f := mustParse(t, `{"tasks":{"a":"go test ./...","b":{"run":"go test ./..."}}}`)
	if f.Tasks["a"].Run != "go test ./..." || f.Tasks["a"].Run != f.Tasks["b"].Run {
		t.Fatalf("a=%q b=%q", f.Tasks["a"].Run, f.Tasks["b"].Run)
	}
	if !reflect.DeepEqual(*f.Tasks["a"], *f.Tasks["b"]) {
		t.Fatalf("a=%+v b=%+v", *f.Tasks["a"], *f.Tasks["b"])
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{"unknown top-level field", `{"tasks":{"a":"x"},"bogus":1}`, "bogus"},
		{"unknown task field", `{"tasks":{"a":{"run":"x","bogus":1}}}`, "bogus"},
		{"no tasks", `{}`, "no tasks"},
		{"empty tasks", `{"tasks":{}}`, "no tasks"},
		{"bad existence", `{"existence":"all","tasks":{"a":"x"}}`, "existence"},
		{"bad home", `{"home":"tmp","tasks":{"a":"x"}}`, "home"},
		{"mount with slash", `{"mounts":["a/node_modules"],"tasks":{"a":"x"}}`, "mount"},
		{"mount with star", `{"mounts":["node_*"],"tasks":{"a":"x"}}`, "mount"},
		{"mount with question", `{"mounts":["node?"],"tasks":{"a":"x"}}`, "mount"},
		{"mount with bracket", `{"mounts":["[n]"],"tasks":{"a":"x"}}`, "mount"},
		{"empty mount", `{"mounts":[""],"tasks":{"a":"x"}}`, "mount"},
		{"bad scope glob", `{"scope":["src/[a"],"tasks":{"a":"x"}}`, "scope"},
		{"empty scope glob", `{"scope":[""],"tasks":{"a":"x"}}`, "scope"},
		{"bad always glob", `{"always":["[z"],"tasks":{"a":"x"}}`, "always"},
		{"bad task scope glob", `{"tasks":{"a":{"run":"x","scope":["[z"]}}}`, "scope"},
		{"bad task always glob", `{"tasks":{"a":{"run":"x","always":["[z"]}}}`, "always"},
		{"empty run", `{"tasks":{"a":""}}`, "no command"},
		{"blank run", `{"tasks":{"a":{"run":"   "}}}`, "no command"},
		{"null task", `{"tasks":{"a":null}}`, "no command"},
		{"name with space", `{"tasks":{"a b":"x"}}`, "task name"},
		{"name with slash", `{"tasks":{"a/b":"x"}}`, "task name"},
		{"name with bracket", `{"tasks":{"a[1]":"x"}}`, "task name"},
		{"cwd escapes", `{"tasks":{"a":{"run":"x","cwd":"../x"}}}`, "cwd"},
		{"cwd escapes after clean", `{"tasks":{"a":{"run":"x","cwd":"a/../../x"}}}`, "cwd"},
		{"cwd is parent", `{"tasks":{"a":{"run":"x","cwd":".."}}}`, "cwd"},
		{"cwd absolute", `{"tasks":{"a":{"run":"x","cwd":"/etc"}}}`, "cwd"},
		{"bad timeout", `{"tasks":{"a":{"run":"x","timeout":"ten minutes"}}}`, "timeout"},
		{"zero timeout", `{"tasks":{"a":{"run":"x","timeout":"0s"}}}`, "timeout"},
		{"negative timeout", `{"tasks":{"a":{"run":"x","timeout":"-1m"}}}`, "timeout"},
		{"split without files", `{"tasks":{"a":{"run":"x","split":{"buckets":2}}}}`, "split needs files"},
		{"split bad files glob", `{"tasks":{"a":{"run":"x","split":{"files":["[z"],"buckets":2}}}}`, "split.files"},
		{"bucket without buckets", `{"tasks":{"a":{"run":"x","split":{"files":["**"]}}}}`, "buckets"},
		{"bucket explicit without buckets", `{"tasks":{"a":{"run":"x","split":{"files":["**"],"by":"bucket"}}}}`, "buckets"},
		{"unknown split.by", `{"tasks":{"a":{"run":"x","split":{"files":["**"],"by":"folder"}}}}`, "split.by"},
		{"unknown split field", `{"tasks":{"a":{"run":"x","split":{"files":["**"],"by":"file","bogus":1}}}}`, "bogus"},
		{"needs unknown", `{"tasks":{"a":{"run":"x","needs":["zz"]}}}`, "unknown task"},
		{"needs self", `{"tasks":{"a":{"run":"x","needs":["a"]}}}`, "itself"},
		{"2-cycle", `{"tasks":{"a":{"run":"x","needs":["b"]},"b":{"run":"x","needs":["a"]}}}`, "cycle"},
		{"3-cycle", `{"tasks":{"a":{"run":"x","needs":["b"]},"b":{"run":"x","needs":["c"]},"c":{"run":"x","needs":["a"]}}}`, "cycle"},
		{"not json", `{"tasks":`, "dejamo.json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.src))
			if err == nil {
				t.Fatalf("Parse(%s) succeeded, want error mentioning %q", c.src, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Parse(%s) = %v, want error mentioning %q", c.src, err, c.want)
			}
		})
	}
}

func TestDefaults(t *testing.T) {
	f := mustParse(t, `{"tasks":{"a":"x"}}`)
	if !reflect.DeepEqual(f.Scope, []string{"**"}) {
		t.Errorf("Scope = %v", f.Scope)
	}
	if !reflect.DeepEqual(f.Mounts, []string{"node_modules"}) {
		t.Errorf("Mounts = %v", f.Mounts)
	}
	if f.Existence != "ancestors" || f.Home != "empty" {
		t.Errorf("Existence = %q, Home = %q", f.Existence, f.Home)
	}
	f = mustParse(t, `{"existence":"listed","home":"host","mounts":["vendor",".venv"],"tasks":{"a":"x"}}`)
	if f.Existence != "listed" || f.Home != "host" || !reflect.DeepEqual(f.Mounts, []string{"vendor", ".venv"}) {
		t.Errorf("explicit values not kept: %q %q %v", f.Existence, f.Home, f.Mounts)
	}
}

func TestCwdNormalisation(t *testing.T) {
	f := mustParse(t, `{"tasks":{
		"a":{"run":"x","cwd":"./packages/a/"},
		"b":{"run":"x","cwd":"."},
		"c":{"run":"x","cwd":"./"},
		"d":{"run":"x","cwd":"packages//b/../c"},
		"e":{"run":"x"}}}`)
	want := map[string]string{"a": "packages/a", "b": "", "c": "", "d": "packages/c", "e": ""}
	for n, w := range want {
		if got := f.Tasks[n].Cwd; got != w {
			t.Errorf("task %s: Cwd = %q, want %q", n, got, w)
		}
	}
}

func TestSelect(t *testing.T) {
	f := mustParse(t, `{"tasks":{
		"x":{"run":"x","needs":["y"]},
		"y":{"run":"y","needs":["z","w"]},
		"z":"z","w":{"run":"w","needs":["z"]},"other":"o","b":"b"}}`)
	all, err := f.Select(nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"b", "other", "w", "x", "y", "z"}; !reflect.DeepEqual(all, want) {
		t.Errorf("Select(nil) = %v, want %v", all, want)
	}
	all2, _ := f.Select([]string{})
	if !reflect.DeepEqual(all, all2) || !reflect.DeepEqual(all, f.TaskNames()) {
		t.Errorf("Select([]) = %v, TaskNames = %v", all2, f.TaskNames())
	}
	got, err := f.Select([]string{"x"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"w", "x", "y", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Select([x]) = %v, want %v", got, want)
	}
	got, _ = f.Select([]string{"w", "b"})
	if want := []string{"b", "w", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Select([w b]) = %v, want %v", got, want)
	}
	if _, err := f.Select([]string{"x", "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("Select unknown: %v", err)
	}
}

func TestInstancesWithoutSplit(t *testing.T) {
	f := mustParse(t, `{
		"scope":["src/**"],
		"always":["file-always.txt"],
		"env":["ZED","CI","SHARED"],
		"tasks":{
			"lint":{"run":"lint","env":["SHARED","ALPHA",""],"always":["task-always.txt"],"timeout":"90s","portable":true,"network":true,"cpus":-1,"needs":["build"]},
			"build":{"run":"build","scope":["lib/**"]}
		}}`)
	insts, err := f.Instances([]string{"build", "lint"}, []string{"lib/a.go", "src/b.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 2 {
		t.Fatalf("got %d instances", len(insts))
	}
	b, l := insts[0], insts[1]
	if b.Name != "build" || b.Task != "build" || l.Name != "lint" || l.Run != "lint" {
		t.Fatalf("names: %+v %+v", b.Name, l.Name)
	}
	if !reflect.DeepEqual(b.Scope, []string{"lib/**"}) || !b.ScopeSet.Match("lib/a.go") || b.ScopeSet.Match("src/b.go") {
		t.Errorf("task scope did not override: %v", b.Scope)
	}
	if !reflect.DeepEqual(l.Scope, []string{"src/**"}) || !l.ScopeSet.Match("src/b.go") {
		t.Errorf("file scope not inherited: %v", l.Scope)
	}
	wantAlways := append(append([]string(nil), DefaultAlways...), "file-always.txt", "task-always.txt")
	if !reflect.DeepEqual(l.Always, wantAlways) {
		t.Errorf("Always = %v\nwant %v", l.Always, wantAlways)
	}
	found := false
	for _, a := range b.Always {
		found = found || a == "**/pnpm-lock.yaml"
	}
	if !found || b.Always[len(b.Always)-1] != "file-always.txt" {
		t.Errorf("build Always = %v", b.Always)
	}
	if want := []string{"ALPHA", "CI", "SHARED", "ZED"}; !reflect.DeepEqual(l.Env, want) {
		t.Errorf("Env = %v, want %v", l.Env, want)
	}
	if want := []string{"CI", "SHARED", "ZED"}; !reflect.DeepEqual(b.Env, want) {
		t.Errorf("build Env = %v, want %v", b.Env, want)
	}
	if l.Timeout != 90*time.Second || b.Timeout != 0 {
		t.Errorf("Timeout = %v, %v", l.Timeout, b.Timeout)
	}
	if !l.Portable || !l.Network || l.Cpus != -1 || !reflect.DeepEqual(l.Needs, []string{"build"}) {
		t.Errorf("flags lost: %+v", l)
	}
	if len(b.Files) != 0 {
		t.Errorf("unsplit instance has files: %v", b.Files)
	}
	// Defaults are not modified through the returned slice.
	l.Always[0] = "mutated"
	if DefaultAlways[0] == "mutated" {
		t.Errorf("Instances aliases DefaultAlways")
	}

	// A mistake every command would hit is reported when the file is read.
	if _, err := Parse([]byte(`{"tasks":{"a":"run {files}"}}`)); err == nil || !strings.Contains(err.Error(), "{files} without split") {
		t.Errorf("{files} without split: %v", err)
	}
}

func genPaths(n int) []string {
	var paths []string
	for i := 0; i < n; i++ {
		paths = append(paths, fmt.Sprintf("pkg%d/src/file%03d.test.ts", i%7, i))
	}
	return paths
}

func sortStrings(s []string) []string {
	s = append([]string(nil), s...)
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

func bucketOf(insts []Instance) map[string]string {
	m := map[string]string{}
	for _, in := range insts {
		for _, f := range in.Files {
			m[f] = in.Name
		}
	}
	return m
}

func TestInstancesSplitByBucket(t *testing.T) {
	f := mustParse(t, `{
		"scope":["**","!pkg3/**"],
		"tasks":{"test":{"run":"vitest run","split":{"files":["**/*.test.ts"],"buckets":8}}}}`)
	paths := genPaths(300)
	paths = append(paths, "pkg1/src/helper.ts", "README.md")
	paths = sortStrings(paths)
	insts, err := f.Instances([]string{"test"}, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, p := range paths {
		if strings.HasSuffix(p, ".test.ts") && !strings.HasPrefix(p, "pkg3/") {
			want[p] = true
		}
	}
	seen := map[string]int{}
	prev := 0
	for _, in := range insts {
		var k, n int
		if _, err := fmt.Sscanf(in.Name, "test[%d/%d]", &k, &n); err != nil || n != 8 || k < 1 || k > 8 {
			t.Fatalf("bad instance name %q", in.Name)
		}
		if k <= prev {
			t.Fatalf("instances out of order: %d after %d", k, prev)
		}
		prev = k
		if len(in.Files) == 0 {
			t.Fatalf("empty instance %s", in.Name)
		}
		if in.Task != "test" {
			t.Fatalf("Task = %q", in.Task)
		}
		for _, p := range in.Files {
			if !want[p] {
				t.Errorf("%s got unwanted file %s", in.Name, p)
			}
			seen[p]++
		}
		if in.Run != "vitest run "+strings.Join(in.Files, " ") {
			t.Errorf("Run = %q", in.Run)
		}
	}
	for p := range want {
		if seen[p] != 1 {
			t.Errorf("file %s in %d instances", p, seen[p])
		}
	}
	if len(seen) != len(want) {
		t.Errorf("seen %d files, want %d", len(seen), len(want))
	}

	// Stability: adding files never moves an existing one.
	before := bucketOf(insts)
	more := sortStrings(append(append([]string(nil), paths...), genPaths(600)[300:]...))
	insts2, err := f.Instances([]string{"test"}, more)
	if err != nil {
		t.Fatal(err)
	}
	after := bucketOf(insts2)
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s moved from %s to %s", p, b, after[p])
		}
	}
	// And a single file on its own lands in the same bucket.
	for _, p := range []string{paths[0], paths[100], paths[200]} {
		if !want[p] {
			continue
		}
		one, _ := f.Instances([]string{"test"}, []string{p})
		if len(one) != 1 || one[0].Name != before[p] {
			t.Errorf("%s alone -> %v, with others -> %s", p, one, before[p])
		}
	}

	// Empty buckets produce no instance; no matching files produce none.
	few, _ := f.Instances([]string{"test"}, []string{"pkg0/a.test.ts"})
	if len(few) != 1 {
		t.Errorf("one file gave %d instances", len(few))
	}
	none, err := f.Instances([]string{"test"}, []string{"README.md"})
	if err != nil || len(none) != 0 {
		t.Errorf("no files gave %v, %v", none, err)
	}
}

func TestInstancesFilesPlaceholderAndCwd(t *testing.T) {
	f := mustParse(t, `{"tasks":{
		"t":{"run":"vitest run {files} --reporter=dot","cwd":"packages/a","split":{"files":["packages/a/**/*.test.ts"],"buckets":1}}}}`)
	insts, err := f.Instances([]string{"t"}, []string{"packages/a/src/x.test.ts", "packages/a/src/y.test.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 1 {
		t.Fatalf("%d instances", len(insts))
	}
	in := insts[0]
	if in.Name != "t[1/1]" {
		t.Errorf("Name = %q", in.Name)
	}
	if want := "vitest run src/x.test.ts src/y.test.ts --reporter=dot"; in.Run != want {
		t.Errorf("Run = %q, want %q", in.Run, want)
	}
	if !reflect.DeepEqual(in.Files, []string{"packages/a/src/x.test.ts", "packages/a/src/y.test.ts"}) {
		t.Errorf("Files = %v (must stay repository-relative)", in.Files)
	}
	if in.Cwd != "packages/a" {
		t.Errorf("Cwd = %q", in.Cwd)
	}
}

func TestInstancesShellQuoting(t *testing.T) {
	// A newline in a name is quoted correctly too (checked directly here:
	// glob "**" does not currently match names containing a newline).
	for _, name := range []string{"new\nline", "", "-dash", "'", "a'b'c"} {
		out, err := exec.Command("/bin/sh", "-c", "printf '%s|' "+shellQuote(name)).Output()
		if err != nil || string(out) != name+"|" {
			t.Errorf("shellQuote(%q) -> sh printed %q, %v", name, out, err)
		}
	}
	names := []string{
		"d/a b.txt",
		"d/it's.txt",
		"d/q\"uote.txt",
		"d/$HOME.txt",
		"d/`id`.txt",
		"d/semi;colon.txt",
		"d/star*.txt",
		"d/back\\slash.txt",
		"d/tab\there.txt",
		"d/ünïcode.txt",
		"d/plain-name_1.txt",
		"d/'''.txt",
	}
	for _, by := range []string{`"by":"file"`, `"buckets":3`} {
		for _, run := range []string{`printf '%s\\n'`, `printf '%s\\n' {files}`} {
			src := `{"tasks":{"p":{"run":"` + run + `","split":{"files":["d/**"],` + by + `}}}}`
			f := mustParse(t, src)
			insts, err := f.Instances([]string{"p"}, sortStrings(names))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, in := range insts {
				out, err := exec.Command("/bin/sh", "-c", in.Run).Output()
				if err != nil {
					t.Fatalf("%q: %v", in.Run, err)
				}
				fixed := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
				if !reflect.DeepEqual(fixed, in.Files) {
					t.Errorf("%s: shell saw %q, want %q", in.Run, fixed, in.Files)
				}
				got = append(got, fixed...)
			}
			if !reflect.DeepEqual(sortStrings(got), sortStrings(names)) {
				t.Errorf("%s/%s: names = %q", by, run, got)
			}
		}
	}
}

func TestInstancesSplitByFile(t *testing.T) {
	f := mustParse(t, `{"tasks":{"test":{"run":"jest","split":{"files":["**/*.test.ts"],"by":"file"}}}}`)
	paths := []string{"a/x.test.ts", "b/y.test.ts", "b/y.ts", "c/z.test.ts"}
	insts, err := f.Instances([]string{"test"}, paths)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, in := range insts {
		names = append(names, in.Name)
		if len(in.Files) != 1 || in.Run != "jest "+in.Files[0] || in.Name != "test["+in.Files[0]+"]" {
			t.Errorf("instance %+v", in)
		}
	}
	if want := []string{"test[a/x.test.ts]", "test[b/y.test.ts]", "test[c/z.test.ts]"}; !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if f.Tasks["test"].Split.By != "file" {
		t.Errorf("By = %q", f.Tasks["test"].Split.By)
	}
	f = mustParse(t, `{"tasks":{"t":{"run":"x","split":{"files":["**"],"buckets":2}}}}`)
	if f.Tasks["t"].Split.By != "bucket" {
		t.Errorf("default By = %q", f.Tasks["t"].Split.By)
	}
}

func TestInstancesSplitByDir(t *testing.T) {
	f := mustParse(t, `{"tasks":{"test":{"run":"go test {files}","split":{"files":["**/*.go"],"by":"dir"}}}}`)
	paths := []string{"b/y.go", "b/y_test.go", "main.go", "pkg/a/x.go", "pkg/a/z.go", "pkg/-odd/o.go", "README.md"}
	insts, err := f.Instances([]string{"test"}, paths)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var names []string
	for _, in := range insts {
		names = append(names, in.Name)
		got[in.Name] = in.Run
	}
	want := []string{"test[.]", "test[b]", "test[pkg/-odd]", "test[pkg/a]"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	for name, run := range map[string]string{
		"test[.]": "go test .", "test[b]": "go test ./b", "test[pkg/a]": "go test ./pkg/a", "test[pkg/-odd]": "go test ./pkg/-odd",
	} {
		if got[name] != run {
			t.Errorf("%s runs %q, want %q", name, got[name], run)
		}
	}
	if n := len(insts[1].Files); n != 2 {
		t.Errorf("test[b] has %d files, want 2", n)
	}

	// Paths are relative to cwd, and the cwd itself is ".".
	f = mustParse(t, `{"tasks":{"test":{"run":"go test","cwd":"mod","split":{"files":["mod/**/*.go"],"by":"dir"}}}}`)
	insts, err = f.Instances([]string{"test"}, []string{"mod/a.go", "mod/sub/b.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 2 || insts[0].Run != "go test ." || insts[1].Run != "go test ./sub" {
		t.Errorf("with cwd: %+v", insts)
	}

	// With buckets, each group runs once for all its directories.
	f = mustParse(t, `{"tasks":{"test":{"run":"go test","split":{"files":["**/*.go"],"by":"dir","buckets":2}}}}`)
	insts, err = f.Instances([]string{"test"}, paths)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, in := range insts {
		if !strings.HasPrefix(in.Name, "test[") || !strings.HasSuffix(in.Name, "/2]") {
			t.Errorf("bucket name %q", in.Name)
		}
		for _, d := range strings.Fields(strings.TrimPrefix(in.Run, "go test ")) {
			if seen[d] {
				t.Errorf("directory %s in two groups", d)
			}
			seen[d] = true
		}
	}
	if len(seen) != 4 {
		t.Errorf("groups cover %v, want the 4 directories", seen)
	}
	if _, err := Parse([]byte(`{"tasks":{"t":{"run":"x","split":{"files":["**"],"by":"dir","buckets":-1}}}}`)); err == nil {
		t.Error("negative buckets were accepted")
	}
}

func TestTrustSection(t *testing.T) {
	f := mustParse(t, `{
		"tasks":{"a":"x"},
		"store":["git:origin"],
		"trust":{
			"keys":[{"id":"66687aadf862bd77","public":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","tier":"dev","name":"alice laptop"}],
			"github":{"repository":"owner/name","workflows":["owner/name/.github/workflows/dejamo.yml@refs/heads/main"],"runners":["github-hosted"],"maxAgeDays":7,"tier":"ci","issuer":"https://token.actions.githubusercontent.com"},
			"accept":{"pr":["ci"],"local":["self","dev","ci"]},
			"isolation":{"ci":["ns"],"dev":[]}
		}}`)
	p := f.Trust
	if p == nil {
		t.Fatal("Trust is nil")
	}
	if len(p.Keys) != 1 || p.Keys[0].ID != "66687aadf862bd77" || p.Keys[0].Pub != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=" || p.Keys[0].Tier != "dev" || p.Keys[0].Name != "alice laptop" {
		t.Errorf("Keys = %+v", p.Keys)
	}
	g := p.GitHub
	if g == nil || g.Repository != "owner/name" || g.MaxAgeDays != 7 || g.Tier != "ci" ||
		g.Issuer != "https://token.actions.githubusercontent.com" ||
		!reflect.DeepEqual(g.Workflows, []string{"owner/name/.github/workflows/dejamo.yml@refs/heads/main"}) ||
		!reflect.DeepEqual(g.Runners, []string{"github-hosted"}) {
		t.Errorf("GitHub = %+v", g)
	}
	if !reflect.DeepEqual(p.Accept, map[string][]string{"pr": {"ci"}, "local": {"self", "dev", "ci"}}) {
		t.Errorf("Accept = %v", p.Accept)
	}
	if !reflect.DeepEqual(p.Isolation, map[string][]string{"ci": {"ns"}, "dev": {}}) {
		t.Errorf("Isolation = %v", p.Isolation)
	}
	if !p.Accepts("pr", "ci") || p.Accepts("pr", "dev") {
		t.Errorf("Accepts disagrees with parsed policy")
	}
	if !reflect.DeepEqual(f.Store, []string{"git:origin"}) {
		t.Errorf("Store = %v", f.Store)
	}
	if _, err := Parse([]byte(`{"tasks":{"a":"x"},"trust":{"bogus":1}}`)); err == nil {
		t.Errorf("unknown field inside trust accepted")
	}
	if mustParse(t, `{"tasks":{"a":"x"}}`).Trust != nil {
		t.Errorf("Trust set without a trust section")
	}
}
