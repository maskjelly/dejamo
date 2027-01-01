//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// smokeTask is one task of dejamo's --json report.
type smokeTask struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Why        string `json:"why"`
	Signer     string `json:"signer"`
	Tier       string `json:"tier"`
	Exit       int    `json:"exit"`
	DurationMs int64  `json:"durationMs"`
	Read       int    `json:"read"`
	Scope      int    `json:"scope"`
	Log        string `json:"log"`
	Error      string `json:"error"`
	Record     string `json:"record"`
}

// smokeReport is dejamo's --json report.
type smokeReport struct {
	OK        bool           `json:"ok"`
	Stage     string         `json:"stage"`
	Isolation string         `json:"isolation"`
	Deps      string         `json:"deps"`
	Tracker   string         `json:"tracker"`
	PlanOnly  bool           `json:"planOnly"`
	Counts    map[string]int `json:"counts"`
	Tasks     []smokeTask    `json:"tasks"`
	Warnings  []string       `json:"warnings"`

	res result // the invocation that printed it
}

// task returns the named task, failing the test when it is absent.
func (r *smokeReport) task(t *testing.T, name string) smokeTask {
	t.Helper()
	for _, tk := range r.Tasks {
		if tk.Name == name {
			return tk
		}
	}
	t.Fatalf("no task %q in report:\n%s", name, r.res.Stdout)
	return smokeTask{}
}

// statuses maps each task name to its status.
func (r *smokeReport) statuses() map[string]string {
	m := map[string]string{}
	for _, tk := range r.Tasks {
		m[tk.Name] = tk.Status
	}
	return m
}

// smokeJSON runs dejamo with --json added and decodes its report. wantCode is
// the exit status the invocation must end with.
func smokeJSON(t *testing.T, m *machine, dir string, env []string, wantCode int, args ...string) *smokeReport {
	t.Helper()
	res := m.dejamo(t, dir, env, append(args, "--json")...)
	if res.Code != wantCode {
		t.Fatalf("dejamo %s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.Code, wantCode, res.Stdout, res.Stderr)
	}
	var rep smokeReport
	if err := json.Unmarshal([]byte(res.Stdout), &rep); err != nil {
		t.Fatalf("dejamo %s: stdout is not a JSON report: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, res.Stdout, res.Stderr)
	}
	rep.res = res
	return &rep
}

// smokeWant checks the status of every task of the report against want,
// which must name every task.
func smokeWant(t *testing.T, rep *smokeReport, want map[string]string) {
	t.Helper()
	got := rep.statuses()
	if len(got) != len(want) {
		t.Errorf("tasks %v, want %v\nstderr:\n%s", got, want, rep.res.Stderr)
		return
	}
	for name, st := range want {
		if got[name] != st {
			t.Errorf("task %s: status %q (why %q), want %q\nstderr:\n%s", name, got[name], rep.task(t, name).Why, st, rep.res.Stderr)
		}
	}
}

// smokeAll returns want for every task of names having status st.
func smokeAll(st string, names ...string) map[string]string {
	m := map[string]string{}
	for _, n := range names {
		m[n] = st
	}
	return m
}

// smokeRepo creates a git repository with files and commits them.
func smokeRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := realDir(t)
	git(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		writeFile(t, dir, p, c)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir
}

// smokeConfig renders a dejamo.json.
func smokeConfig(t *testing.T, cfg map[string]any) string {
	t.Helper()
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// smokeLog returns what a task that ran printed.
func smokeLog(t *testing.T, tk smokeTask) string {
	t.Helper()
	if tk.Log == "" {
		t.Fatalf("task %s (%s) has no log", tk.Name, tk.Status)
	}
	b, err := os.ReadFile(tk.Log)
	if err != nil {
		t.Fatalf("task %s: %v", tk.Name, err)
	}
	return string(b)
}

// A user is promised that a second run with nothing changed runs nothing and
// reuses every result.
func TestSmokeSecondRunReusesEverything(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"a": "cat src/a.txt",
			"b": "cat lib/b.txt",
			"c": "echo hello",
		}}),
	})
	rep := smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, smokeAll("passed", "a", "b", "c"))
	if !rep.OK || rep.PlanOnly || rep.Stage != "local" {
		t.Errorf("first run: ok %v planOnly %v stage %q", rep.OK, rep.PlanOnly, rep.Stage)
	}
	for _, tk := range rep.Tasks {
		if tk.Record == "" {
			t.Errorf("%s passed without a record", tk.Name)
		}
	}

	rep = smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, smokeAll("hit", "a", "b", "c"))
	if !rep.OK || rep.Counts["hit"] != 3 || rep.Counts["passed"] != 0 {
		t.Errorf("second run: ok %v counts %v", rep.OK, rep.Counts)
	}
	for _, tk := range rep.Tasks {
		if tk.DurationMs != 0 || tk.Log != "" {
			t.Errorf("%s: reused but ran (durationMs %d, log %q)", tk.Name, tk.DurationMs, tk.Log)
		}
	}
}

// A user is promised that a change re-runs exactly the tasks that read the
// changed file, and nothing when no task read it.
func TestSmokeEditRerunsOnlyTheReader(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt":     "a\n",
		"lib/b.txt":     "b\n",
		"docs/note.txt": "nobody reads me\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"a": "cat src/a.txt",
			"b": "cat lib/b.txt",
		}}),
	})
	rep := smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, smokeAll("passed", "a", "b"))
	if rep.Tracker != "atime" {
		t.Skipf("reads are not tracked on this file system (tracker %q): every task depends on its whole scope", rep.Tracker)
	}

	writeFile(t, repo, "src/a.txt", "a changed\n")
	rep = smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, map[string]string{"a": "passed", "b": "hit"})
	if why := rep.task(t, "a").Why; !strings.Contains(why, "src/a.txt") {
		t.Errorf("a ran because %q, want it to name src/a.txt", why)
	}

	writeFile(t, repo, "docs/note.txt", "still nobody reads me\n")
	rep = smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, smokeAll("hit", "a", "b"))
}

// A user is promised that a task which listed a directory runs again when a
// file is added to that directory.
func TestSmokeNewFileInListedDirectory(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"list": "ls src",
			"b":    "cat lib/b.txt",
		}}),
	})
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), smokeAll("passed", "list", "b"))
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), smokeAll("hit", "list", "b"))

	writeFile(t, repo, "src/new.txt", "new\n")
	rep := smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, map[string]string{"list": "passed", "b": "hit"})
	if log := smokeLog(t, rep.task(t, "list")); !strings.Contains(log, "new.txt") {
		t.Errorf("list did not see the new file:\n%s", log)
	}
}

// A user is promised that a failure is reported, fails the run, and is never
// reused as a pass: the check runs again until it passes.
func TestSmokeFailureIsNeverReused(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/flag.txt": "bad\n",
		"lib/b.txt":    "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"check": `test "$(cat src/flag.txt)" = ok`,
			"b":     "cat lib/b.txt",
		}}),
	})
	for i := 0; i < 2; i++ {
		rep := smokeJSON(t, m, repo, nil, 1, "run")
		smokeWant(t, rep, map[string]string{"check": "failed", "b": []string{"passed", "hit"}[i]})
		if rep.OK {
			t.Errorf("run %d: ok with a failed task", i+1)
		}
		if tk := rep.task(t, "check"); tk.Exit == 0 || tk.Record != "" {
			t.Errorf("run %d: failed task has exit %d, record %q", i+1, tk.Exit, tk.Record)
		}
	}
	plan := smokeJSON(t, m, repo, nil, 3, "plan", "--exit-code")
	smokeWant(t, plan, map[string]string{"check": "miss", "b": "hit"})

	writeFile(t, repo, "src/flag.txt", "ok\n")
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), map[string]string{"check": "passed", "b": "hit"})
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), smokeAll("hit", "check", "b"))
}

// A user is promised that plan runs nothing, says what would run and why, and
// that --exit-code tells "nothing to do" (0) from "something to do" (3).
func TestSmokePlan(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"a": "cat src/a.txt",
			"b": "cat lib/b.txt",
		}}),
	})
	// Without --exit-code a plan with work left still exits 0.
	rep := smokeJSON(t, m, repo, nil, 0, "plan")
	smokeWant(t, rep, smokeAll("miss", "a", "b"))
	if !rep.PlanOnly || rep.OK {
		t.Errorf("plan: planOnly %v ok %v, want true false", rep.PlanOnly, rep.OK)
	}
	for _, tk := range rep.Tasks {
		if tk.Why == "" || tk.DurationMs != 0 || tk.Log != "" || tk.Record != "" {
			t.Errorf("plan: task %+v: want a reason and no trace of running", tk)
		}
	}
	smokeJSON(t, m, repo, nil, 3, "plan", "--exit-code")

	// The plans ran nothing and recorded nothing: the run does all the work.
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), smokeAll("passed", "a", "b"))

	rep = smokeJSON(t, m, repo, nil, 0, "plan", "--exit-code")
	smokeWant(t, rep, smokeAll("hit", "a", "b"))
	if !rep.OK {
		t.Error("plan with every result present: ok false")
	}

	writeFile(t, repo, "src/a.txt", "a changed\n")
	rep = smokeJSON(t, m, repo, nil, 3, "plan", "--exit-code")
	if rep.Tracker == "" || rep.Tracker == "atime" {
		smokeWant(t, rep, map[string]string{"a": "miss", "b": "hit"})
	}
	if why := rep.task(t, "a").Why; !strings.Contains(why, "src/a.txt") {
		t.Errorf("a would run because %q, want it to name src/a.txt", why)
	}
}

// A user is promised that explain names the files a reused result depends on.
func TestSmokeExplainNamesFiles(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"a": "cat src/a.txt",
		}}),
	})
	rep := smokeJSON(t, m, repo, nil, 0, "explain", "a")
	if tk := rep.task(t, "a"); tk.Status != "miss" || tk.Why == "" {
		t.Errorf("before any run: %+v, want miss with a reason", tk)
	}
	if rep.Tracker != "" && rep.Tracker != "atime" {
		t.Skipf("reads are not tracked (tracker %q)", rep.Tracker)
	}
	smokeJSON(t, m, repo, nil, 0, "run")

	// The file list is only in the human output (stderr with --json): the
	// JSON report carries the record id, not the record's manifest.
	rep = smokeJSON(t, m, repo, nil, 0, "explain", "a", "--files")
	tk := rep.task(t, "a")
	if tk.Status != "hit" || tk.Record == "" {
		t.Fatalf("after a run: %+v, want a hit with a record", tk)
	}
	var listed []string
	for _, l := range strings.Split(rep.res.Stderr, "\n") {
		if strings.HasPrefix(l, "    ") {
			listed = append(listed, strings.TrimSpace(l))
		}
	}
	sort.Strings(listed)
	if strings.Join(listed, ",") != "src/a.txt" {
		t.Errorf("explain --files listed %q, want just src/a.txt\n%s", listed, rep.res.Stderr)
	}
	if !strings.Contains(rep.res.Stderr, tk.Record[:16]) {
		t.Errorf("explain does not name result %s:\n%s", tk.Record[:16], rep.res.Stderr)
	}
}

var smokeSetupLine = regexp.MustCompile(`(?m)^\s*\S+\s+setup\s+(passed|reused)`)

// smokeSetupStatus returns "passed" when the run executed the setup command,
// "reused" when it used an earlier install, "" when it needed none. The JSON
// report has no setup field, so this reads the progress line.
func smokeSetupStatus(rep *smokeReport) string {
	if m := smokeSetupLine.FindStringSubmatch(rep.res.Stderr); m != nil {
		return m[1]
	}
	return ""
}

// A user is promised that the setup command installs into dejamo's own copy,
// once per set of setup files, that tasks see what it installed, and that the
// work tree is left alone.
func TestSmokeSetupInstallsOutsideTheWorkTree(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		".gitignore": "deps\n",
		"tool.cfg":   "version 1\n",
		"src/a.txt":  "a\n",
		"dejamo.json": smokeConfig(t, map[string]any{
			"mounts": []string{"deps"},
			"setup":  map[string]any{"run": "mkdir -p deps && cat tool.cfg > deps/installed.txt", "files": []string{"tool.cfg"}},
			"tasks": map[string]any{
				"use":   "cat deps/installed.txt",
				"other": "cat src/a.txt",
			},
		}),
	})
	rep := smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, smokeAll("passed", "use", "other"))
	if rep.Deps != "setup" {
		t.Errorf("deps %q, want setup", rep.Deps)
	}
	if got := smokeSetupStatus(rep); got != "passed" {
		t.Errorf("first run: setup %q, want passed\n%s", got, rep.res.Stderr)
	}
	if log := smokeLog(t, rep.task(t, "use")); !strings.Contains(log, "version 1") {
		t.Errorf("use did not see the install:\n%s", log)
	}
	if _, err := os.Lstat(filepath.Join(repo, "deps")); !os.IsNotExist(err) {
		t.Errorf("the work tree gained deps/ (err %v)", err)
	}

	writeFile(t, repo, "src/a.txt", "a changed\n")
	rep = smokeJSON(t, m, repo, nil, 0, "run")
	smokeWant(t, rep, map[string]string{"use": "hit", "other": "passed"})
	if got := smokeSetupStatus(rep); got != "reused" {
		t.Errorf("unchanged setup files: setup %q, want reused\n%s", got, rep.res.Stderr)
	}

	writeFile(t, repo, "tool.cfg", "version 2\n")
	rep = smokeJSON(t, m, repo, nil, 0, "run")
	if got := smokeSetupStatus(rep); got != "passed" {
		t.Errorf("changed setup file: setup %q, want passed\n%s", got, rep.res.Stderr)
	}
	use := rep.task(t, "use")
	if use.Status != "passed" {
		t.Fatalf("use: %s, want passed after the install changed", use.Status)
	}
	if log := smokeLog(t, use); !strings.Contains(log, "version 2") {
		t.Errorf("use did not see the new install:\n%s", log)
	}
	if _, err := os.Lstat(filepath.Join(repo, "deps")); !os.IsNotExist(err) {
		t.Errorf("the work tree gained deps/ (err %v)", err)
	}
}

// A user is promised that the shards of a run together run every task
// exactly once.
func TestSmokeShardsRunEveryTaskOnce(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	tasks := map[string]any{}
	files := map[string]string{}
	var names []string
	for _, n := range []string{"t1", "t2", "t3", "t4", "t5"} {
		files["src/"+n+".txt"] = n + "\n"
		tasks[n] = "cat src/" + n + ".txt"
		names = append(names, n)
	}
	files["dejamo.json"] = smokeConfig(t, map[string]any{"tasks": tasks})
	repo := smokeRepo(t, files)

	ran := map[string]int{}
	for _, shard := range []string{"1/2", "2/2"} {
		rep := smokeJSON(t, m, repo, nil, 0, "run", "--shard", shard)
		mine := 0
		for _, tk := range rep.Tasks {
			switch tk.Status {
			case "passed":
				ran[tk.Name]++
				mine++
			case "other", "hit":
			default:
				t.Errorf("shard %s: %s is %s", shard, tk.Name, tk.Status)
			}
		}
		if mine == 0 {
			t.Errorf("shard %s ran nothing", shard)
		}
	}
	for _, n := range names {
		if ran[n] != 1 {
			t.Errorf("%s ran %d times over both shards, want 1 (%v)", n, ran[n], ran)
		}
	}
	smokeWant(t, smokeJSON(t, m, repo, nil, 0, "plan", "--exit-code"), smokeAll("hit", names...))
	if res := m.dejamo(t, repo, nil, "run", "--shard", "3/2"); res.Code != 2 {
		t.Errorf("--shard 3/2: exit %d, want 2", res.Code)
	}
}

// A user is promised that a task sees only the files of its scope.
func TestSmokeScopeHidesOtherFiles(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"narrow": map[string]any{"run": "cat src/a.txt && test ! -e lib/b.txt && test ! -e lib && ls -A", "scope": []string{"src"}},
			"peek":   map[string]any{"run": "cat lib/b.txt", "scope": []string{"src"}},
			"wide":   "cat lib/b.txt",
		}}),
	})
	rep := smokeJSON(t, m, repo, nil, 1, "run")
	smokeWant(t, rep, map[string]string{"narrow": "passed", "peek": "failed", "wide": "passed"})
	if log := smokeLog(t, rep.task(t, "narrow")); strings.Contains(log, "lib") {
		t.Errorf("narrow listed something outside its scope:\n%s", log)
	}
	if n := rep.task(t, "narrow").Scope; n != 1 {
		t.Errorf("narrow scope has %d files, want 1", n)
	}
	// What lies outside the scope is not part of the result either.
	writeFile(t, repo, "lib/b.txt", "b changed\n")
	rep = smokeJSON(t, m, repo, nil, 1, "run")
	smokeWant(t, rep, map[string]string{"narrow": "hit", "peek": "failed", "wide": "passed"})
}

// A user is promised that a failing setup command is not a riddle: what it
// printed is shown, in the terminal and in the job summary, because on a CI
// machine nobody can open the log file afterwards.
func TestSmokeFailedSetupShowsItsOutput(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	repo := smokeRepo(t, map[string]string{
		"tool.cfg":  "version 1\n",
		"src/a.txt": "a\n",
		"dejamo.json": smokeConfig(t, map[string]any{
			"mounts": []string{"deps"},
			"setup":  map[string]any{"run": "echo registry-said-no-4711; exit 7", "files": []string{"tool.cfg"}},
			"tasks":  map[string]any{"use": "cat src/a.txt"},
		}),
	})
	summary := filepath.Join(realDir(t), "summary.md")
	res := m.dejamo(t, repo, nil, "run", "--summary", summary)
	if res.Code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout+res.Stderr, "registry-said-no-4711") {
		t.Errorf("the output of the failed setup command is not shown:\n%s%s", res.Stdout, res.Stderr)
	}
	md, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md), "registry-said-no-4711") {
		t.Errorf("the job summary does not show the output of the failed setup command:\n%s", md)
	}
}

// smokePublicKey returns the public signing key of a machine.
func smokePublicKey(t *testing.T, m *machine) string {
	t.Helper()
	res := m.dejamo(t, realDir(t), nil, "key")
	if res.Code != 0 {
		t.Fatalf("dejamo key: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	for _, l := range strings.Split(res.Stdout, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "public" {
			return f[1]
		}
	}
	t.Fatalf("dejamo key printed no public key:\n%s", res.Stdout)
	return ""
}

// A user is promised that results travel between machines only through a
// shared store, and are reused there only when the trust policy vouches for
// the machine that made them.
func TestSmokeMachinesShareOnlyThroughAStoreAndPolicy(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	tasks := map[string]any{"a": "cat src/a.txt", "b": "cat lib/b.txt"}
	seed := smokeRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"lib/b.txt":   "b\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": tasks}),
	})
	remote := realDir(t)
	git(t, remote, "init", "-q", "--bare", "-b", "main")
	git(t, seed, "remote", "add", "origin", remote)
	git(t, seed, "push", "-q", "origin", "main")
	cloneA, cloneB := realDir(t), realDir(t)
	git(t, cloneA, "clone", "-q", remote, ".")
	git(t, cloneB, "clone", "-q", remote, ".")
	const store = "git:origin"

	rep := smokeJSON(t, a, cloneA, nil, 0, "run", "--store", store)
	smokeWant(t, rep, smokeAll("passed", "a", "b"))
	if len(rep.Warnings) > 0 {
		t.Errorf("publishing to the store: warnings %q", rep.Warnings)
	}
	if out := git(t, remote, "for-each-ref", "refs/dejamo/"); !strings.Contains(out, "refs/dejamo/records") {
		t.Errorf("remote has no refs/dejamo/records after a run with --store %s:\n%s", store, out)
	}

	// Without the store, machine b knows nothing of a's results.
	smokeWant(t, smokeJSON(t, b, cloneB, nil, 0, "plan"), smokeAll("miss", "a", "b"))

	// With the store b finds them, but the default policy does not accept
	// them: at stage local it accepts the tiers self, dev and ci, and a key
	// is only "dev" when dejamo.json's trust section lists it. An unlisted key
	// of another machine has no tier at all (trust.Verifier: "unknown key").
	rep = smokeJSON(t, b, cloneB, nil, 0, "plan", "--store", store)
	smokeWant(t, rep, smokeAll("miss", "a", "b"))
	for _, tk := range rep.Tasks {
		if !strings.Contains(tk.Why, "not trusted") || !strings.Contains(tk.Why, "unknown key") {
			t.Errorf("%s would run because %q, want a stored result rejected for an unknown key", tk.Name, tk.Why)
		}
	}

	// dejamo.json can list a's key as a developer key. Editing the file is not
	// enough: whose results count is decided by the default branch of
	// origin, so that checking out somebody's branch cannot change it.
	writeFile(t, cloneB, "dejamo.json", smokeConfig(t, map[string]any{
		"tasks": tasks,
		"trust": map[string]any{"keys": []any{map[string]any{"name": "machine-a", "public": smokePublicKey(t, a), "tier": "dev"}}},
	}))
	rep = smokeJSON(t, b, cloneB, nil, 0, "plan", "--store", store)
	smokeWant(t, rep, smokeAll("miss", "a", "b"))
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "decided by the default branch of origin") {
		t.Errorf("an edited trust section that is not used: warnings %q, want a note that the default branch decides", rep.Warnings)
	}
	vouched := func(rep *smokeReport, how string) {
		t.Helper()
		smokeWant(t, rep, smokeAll("hit", "a", "b"))
		for _, tk := range rep.Tasks {
			if tk.Tier != "dev" || tk.Signer != "machine-a" {
				t.Errorf("%s: %s vouched by %q tier %q, want machine-a tier dev", how, tk.Name, tk.Signer, tk.Tier)
			}
		}
	}
	// Committed, the policy can be tried by naming the commit.
	git(t, cloneB, "commit", "-q", "-am", "trust machine a")
	vouched(smokeJSON(t, b, cloneB, nil, 0, "plan", "--store", store, "--policy-rev", "HEAD"), "with --policy-rev HEAD")
	// On the default branch it holds for every clone, at stage local. A
	// pull request still takes results from CI only.
	git(t, cloneB, "push", "-q", "origin", "HEAD:main")
	rep = smokeJSON(t, b, cloneB, nil, 0, "plan", "--store", store)
	vouched(rep, "once on the default branch")
	if len(rep.Warnings) > 0 {
		t.Errorf("policy on the default branch: warnings %q", rep.Warnings)
	}
	smokeWant(t, smokeJSON(t, b, cloneB, nil, 0, "plan", "--store", store, "--stage", "pr", "--policy-rev", "origin/main"), smokeAll("miss", "a", "b"))
	// The policy is still needed: without the store b has nothing to trust.
	smokeWant(t, smokeJSON(t, b, cloneB, nil, 0, "plan"), smokeAll("miss", "a", "b"))
}

// A user is promised that a task does not receive the invoking environment,
// only what dejamo.json declares, and starts with an empty home directory.
func TestSmokeTaskEnvironmentIsClean(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	writeFile(t, m.home, "user/.netrc", "machine example.invalid password secret-e2e\n")
	repo := smokeRepo(t, map[string]string{
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"env": `env; echo "home=$HOME"; ls -A "$HOME"; echo end`,
		}}),
	})
	secrets := []string{"GITHUB_TOKEN=secret-e2e", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=secret-e2e", "SMOKE_UNDECLARED=secret-e2e"}
	rep := smokeJSON(t, m, repo, secrets, 0, "run")
	log := smokeLog(t, rep.task(t, "env"))
	for _, bad := range []string{"GITHUB_TOKEN", "ACTIONS_ID_TOKEN_REQUEST_TOKEN", "SMOKE_UNDECLARED", "secret-e2e"} {
		if strings.Contains(log, bad) {
			t.Errorf("the task saw %q:\n%s", bad, log)
		}
	}
	smokeCheckEmptyHome(t, log, filepath.Join(m.home, "user"))
}

// smokeCheckEmptyHome checks the output of `echo "home=$HOME"; ls -A "$HOME";
// echo end`: an empty home that is not the invoking user's.
func smokeCheckEmptyHome(t *testing.T, log, invoking string) {
	t.Helper()
	_, after, ok := strings.Cut(log, "home=")
	if !ok {
		t.Fatalf("no home= line:\n%s", log)
	}
	lines := strings.Split(strings.TrimSpace(after), "\n")
	if lines[0] == invoking || lines[0] == "" {
		t.Errorf("task home is %q, want a fresh directory", lines[0])
	}
	if len(lines) != 2 || lines[1] != "end" {
		t.Errorf("task home is not empty: %q", lines[1:])
	}
}

// A user is promised that dejamo cleans up after itself: nothing it creates
// outlives the invocation in the temporary directory.
func TestSmokeLeavesNothingInTMPDIR(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	tmp := realDir(t)
	env := []string{"TMPDIR=" + tmp}
	seed := smokeRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"a":    "cat src/a.txt",
			"fail": "exit 3",
		}}),
	})
	remote := realDir(t)
	git(t, remote, "init", "-q", "--bare", "-b", "main")
	git(t, seed, "remote", "add", "origin", remote)
	smokeJSON(t, m, seed, env, 1, "run", "--store", "git:origin")
	smokeJSON(t, m, seed, env, 3, "plan", "--exit-code", "--store", "git:origin")
	m.dejamo(t, seed, env, "doctor")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("left behind in TMPDIR: %s", e.Name())
	}
}

// A file that a task looked for and did not find is a dependency dejamo cannot
// see: asking whether a name exists leaves no trace. A user is promised that
// existence "scope" covers it, because then every file added to the task's
// scope counts. The default, "ancestors", covers it only where the task read
// something in the same directory or below it; docs/limits.md says so.
func TestSmokeCreatingAMissingFileTheTaskLookedForReruns(t *testing.T) {
	t.Parallel()
	probe := func(t *testing.T, existence string) *smokeReport {
		m := newMachine(t)
		cfg := map[string]any{"tasks": map[string]any{
			// Like a tool that uses an optional config file when present.
			"probe": "if test -e src/extra.cfg; then cat src/extra.cfg; else echo defaults; fi",
		}}
		if existence != "" {
			cfg["existence"] = existence
		}
		repo := smokeRepo(t, map[string]string{"src/a.txt": "a\n", "dejamo.json": smokeConfig(t, cfg)})
		smokeWant(t, smokeJSON(t, m, repo, nil, 0, "run"), map[string]string{"probe": "passed"})
		smokeWant(t, smokeJSON(t, m, repo, nil, 0, "plan", "--exit-code"), map[string]string{"probe": "hit"})
		writeFile(t, repo, "src/extra.cfg", "strict\n")
		return smokeJSON(t, m, repo, nil, 0, "plan")
	}
	t.Run("scope", func(t *testing.T) {
		smokeWant(t, probe(t, "scope"), map[string]string{"probe": "miss"})
	})
	t.Run("default", func(t *testing.T) {
		rep := probe(t, "")
		if rep.task(t, "probe").Status == "miss" {
			return
		}
		t.Skip("known limit (docs/limits.md): with the default existence \"ancestors\", a task that looks for a missing file in a directory it reads nothing from is reused after the file appears")
	})
}
