package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/config"
)

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// git tidies a repository in the background after a fetch or a push,
	// which would still be writing when the test's directory is removed.
	t.Setenv("GIT_CONFIG_COUNT", "3")
	t.Setenv("GIT_CONFIG_KEY_0", "gc.auto")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	t.Setenv("GIT_CONFIG_KEY_1", "maintenance.auto")
	t.Setenv("GIT_CONFIG_VALUE_1", "false")
	t.Setenv("GIT_CONFIG_KEY_2", "receive.autogc")
	t.Setenv("GIT_CONFIG_VALUE_2", "false")
	t.Setenv("DEJAMO_HOME", t.TempDir())
	t.Setenv("DEJAMO_KEY_FILE", filepath.Join(t.TempDir(), "key.json"))
	t.Setenv("NO_COLOR", "1")
	for _, n := range []string{"GITHUB_EVENT_NAME", "GITHUB_ACTIONS", "ACTIONS_ID_TOKEN_REQUEST_URL",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN", "DEJAMO_STAGE", "GITHUB_OUTPUT", "GITHUB_SHA", "GITHUB_RUN_ID"} {
		t.Setenv(n, "")
	}
}

func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := tempDir(t)
	git(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		write(t, dir, p, c)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	return dir
}

func cfgJSON(t *testing.T, tasks map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tasks": tasks})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dejamo runs the command line and returns exit code, stdout and stderr.
func dejamo(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func basicRepo(t *testing.T) string {
	return newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"lib/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"alpha": "cat src/a.txt", "beta": "cat lib/b.txt"}),
	})
}

type runJSON struct {
	OK     bool           `json:"ok"`
	Stage  string         `json:"stage"`
	Counts map[string]int `json:"counts"`
	Tasks  []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Key    string `json:"key"`
	} `json:"tasks"`
}

func parseJSON(t *testing.T, s string) runJSON {
	t.Helper()
	var r runJSON
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
	return r
}

// a
func TestRunExitsZeroAndPrintsOneLinePerTask(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	code, out, errs := dejamo(t, "run", "-C", repo)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out, errs)
	}
	for _, name := range []string{"alpha", "beta"} {
		n := 0
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, " "+name+" ") || strings.HasSuffix(l, " "+name) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d lines mention %s:\n%s", n, name, out)
		}
	}
}

func TestRunExitsOneAndShowsTheFailingLog(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"dejamo.json": cfgJSON(t, map[string]any{"bad": "echo BOOM-MARKER-42; exit 1", "good": "true"}),
	})
	code, out, errs := dejamo(t, "run", "-C", repo)
	if code != 1 {
		t.Errorf("exit %d, want 1\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, "BOOM-MARKER-42") {
		t.Errorf("stdout lacks the failing task's log:\n%s", out)
	}
}

func TestRunExitsTwoWhenItCannotRun(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	code, out, errs := dejamo(t, "run", "-C", repo, "nosuchtask")
	if code != 2 || !strings.Contains(errs, "nosuchtask") {
		t.Errorf("unknown task: exit %d\n%s%s", code, out, errs)
	}

	empty := newRepo(t, map[string]string{"x.txt": "x"})
	code, out, errs = dejamo(t, "run", "-C", empty)
	if code != 2 || !strings.Contains(errs, "dejamo init") {
		t.Errorf("no dejamo.json: exit %d\n%s%s", code, out, errs)
	}

	outside := tempDir(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(outside))
	code, out, errs = dejamo(t, "run", "-C", outside)
	if code != 2 || !strings.Contains(errs, "git") {
		t.Errorf("outside git: exit %d\n%s%s", code, out, errs)
	}
}

// b
func TestRunJSON(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	code, out, errs := dejamo(t, "run", "--json", "-C", repo)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, errs)
	}
	r := parseJSON(t, out)
	if !r.OK || r.Stage != "local" || r.Counts["passed"] != 2 || len(r.Tasks) != 2 {
		t.Errorf("report %+v", r)
	}
	for _, task := range r.Tasks {
		if task.Name == "" || task.Status != "passed" || len(task.Key) != 64 {
			t.Errorf("task %+v", task)
		}
	}
	if !strings.Contains(errs, "alpha") {
		t.Errorf("human progress not on stderr:\n%s", errs)
	}
}

// c
func TestPlanExitCode(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	if code, _, errs := dejamo(t, "plan", "-C", repo); code != 0 {
		t.Errorf("plan: exit %d\n%s", code, errs)
	}
	if code, out, errs := dejamo(t, "plan", "--exit-code", "-C", repo); code != 3 {
		t.Errorf("plan --exit-code before a run: exit %d\n%s%s", code, out, errs)
	}
	if code, _, errs := dejamo(t, "run", "-C", repo); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, errs)
	}
	if code, out, errs := dejamo(t, "plan", "--exit-code", "-C", repo); code != 0 {
		t.Errorf("plan --exit-code after a run: exit %d\n%s%s", code, out, errs)
	}
}

// d
func TestPlanGitHubOutput(t *testing.T) {
	isolate(t)
	tasks := map[string]any{}
	files := map[string]string{}
	for _, n := range []string{"t1", "t2", "t3"} {
		files["src/"+n+".txt"] = n
		tasks[n] = "cat src/" + n + ".txt"
	}
	files["dejamo.json"] = cfgJSON(t, tasks)
	repo := newRepo(t, files)
	ghOut := filepath.Join(t.TempDir(), "out")
	t.Setenv("GITHUB_OUTPUT", ghOut)

	readOut := func() map[string]string {
		b, err := os.ReadFile(ghOut)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			k, v, _ := strings.Cut(l, "=")
			m[k] = v
		}
		os.Remove(ghOut)
		return m
	}
	if code, _, errs := dejamo(t, "plan", "--shards", "4", "--github-output", "-C", repo); code != 0 {
		t.Fatalf("exit %d\n%s", code, errs)
	}
	m := readOut()
	if m["hits"] != "0" || m["misses"] != "3" {
		t.Errorf("outputs %v", m)
	}
	var matrix []string
	if err := json.Unmarshal([]byte(m["matrix"]), &matrix); err != nil {
		t.Fatalf("matrix %q: %v", m["matrix"], err)
	}
	if strings.Join(matrix, ",") != "1/3,2/3,3/3" {
		t.Errorf("matrix %v, want [1/3 2/3 3/3]", matrix)
	}

	if code, _, errs := dejamo(t, "run", "-C", repo); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, errs)
	}
	if code, _, errs := dejamo(t, "plan", "--shards", "4", "--github-output", "-C", repo); code != 0 {
		t.Fatalf("exit %d\n%s", code, errs)
	}
	m = readOut()
	if m["hits"] != "3" || m["misses"] != "0" || m["matrix"] != "[]" {
		t.Errorf("after run: outputs %v, want hits=3 misses=0 matrix=[]", m)
	}
}

// e
func TestShardFlagValidationAndFlagOrder(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	for _, bad := range []string{"0/2", "3/2", "x"} {
		if code, out, errs := dejamo(t, "run", "--shard", bad, "-C", repo); code != 2 {
			t.Errorf("--shard %s: exit %d\n%s%s", bad, code, out, errs)
		}
	}
	code, out, errs := dejamo(t, "run", "alpha", "--json", "-C", repo)
	if code != 0 {
		t.Fatalf("flags after task: exit %d\n%s", code, errs)
	}
	r := parseJSON(t, out)
	if len(r.Tasks) != 1 || r.Tasks[0].Name != "alpha" {
		t.Errorf("tasks %+v, want only alpha", r.Tasks)
	}
	code, out, errs = dejamo(t, "run", "--json", "-C", repo, "beta")
	if code != 0 {
		t.Fatalf("flags before task: exit %d\n%s", code, errs)
	}
	r = parseJSON(t, out)
	if len(r.Tasks) != 1 || r.Tasks[0].Name != "beta" {
		t.Errorf("tasks %+v, want only beta", r.Tasks)
	}
}

// f
func TestRunSummaryMarkdown(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	summary := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(summary, []byte("previous\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := dejamo(t, "run", "--summary", summary, "-C", repo); code != 0 {
		t.Fatalf("exit %d\n%s", code, errs)
	}
	b, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.HasPrefix(s, "previous\n") {
		t.Errorf("summary was not appended:\n%s", s)
	}
	for _, name := range []string{"alpha", "beta"} {
		if !strings.Contains(s, "| `"+name+"` | passed |") {
			t.Errorf("summary lacks a row for %s:\n%s", name, s)
		}
	}
}

// g
func TestStageDetection(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	event := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(event, []byte(`{"repository":{"default_branch":"trunk"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_PATH", event)
	cases := []struct{ event, ref, flag, want string }{
		{"pull_request", "refs/pull/7/merge", "", "pr"},
		{"pull_request_target", "refs/heads/trunk", "", "pr"},
		{"merge_group", "refs/heads/gh-readonly-queue/trunk/pr-7", "", "queue"},
		{"push", "refs/heads/trunk", "", "main"},
		// A CI job away from the default branch never gets the looser rules
		// of a developer's machine, whatever started it.
		{"push", "refs/heads/feature", "", "pr"},
		{"push", "refs/tags/v1", "", "pr"},
		{"workflow_dispatch", "refs/heads/feature", "", "pr"},
		{"workflow_dispatch", "refs/heads/trunk", "", "main"},
		{"schedule", "refs/heads/trunk", "", "main"},
		{"", "", "", "local"},
		{"pull_request", "refs/pull/7/merge", "main", "main"},
	}
	for _, c := range cases {
		t.Setenv("GITHUB_EVENT_NAME", c.event)
		t.Setenv("GITHUB_REF", c.ref)
		// A shared stage takes its trust policy from a named commit.
		args := []string{"plan", "--json", "-C", repo, "--policy-rev", "HEAD"}
		if c.flag != "" {
			args = append(args, "--stage", c.flag)
		}
		code, out, errs := dejamo(t, args...)
		if code != 0 {
			t.Errorf("%v: exit %d\n%s", c, code, errs)
			continue
		}
		if r := parseJSON(t, out); r.Stage != c.want {
			t.Errorf("event %q ref %q flag %q: stage %q, want %q", c.event, c.ref, c.flag, r.Stage, c.want)
		}
	}
	// Without the event file the default branch is unknown: stay strict.
	t.Setenv("GITHUB_EVENT_PATH", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("GITHUB_EVENT_NAME", "push")
	t.Setenv("GITHUB_REF", "refs/heads/trunk")
	if _, out, _ := dejamo(t, "plan", "--json", "-C", repo, "--policy-rev", "HEAD"); parseJSON(t, out).Stage != "pr" {
		t.Errorf("push with no event file: stage %q, want pr", parseJSON(t, out).Stage)
	}
}

// h
func TestInitWritesAValidConfig(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"package.json":   `{"name":"p","scripts":{"lint":"eslint .","test":"vitest","dev":"vite"}}`,
		"pnpm-lock.yaml": "lockfileVersion: 9\n",
	})
	code, out, errs := dejamo(t, "init", "-C", repo)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	b, err := os.ReadFile(filepath.Join(repo, "dejamo.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatalf("config.Parse: %v\n%s", err, b)
	}
	if cfg.Setup == nil || !strings.Contains(cfg.Setup.Run, "pnpm") {
		t.Errorf("setup = %+v", cfg.Setup)
	}
	if strings.Join(cfg.TaskNames(), ",") != "lint,test" {
		t.Errorf("tasks %v, want lint and test", cfg.TaskNames())
	}
	code, out, errs = dejamo(t, "init", "-C", repo)
	if code == 0 || !strings.Contains(errs, "exists") {
		t.Errorf("second init: exit %d\n%s%s", code, out, errs)
	}
	if b2, _ := os.ReadFile(filepath.Join(repo, "dejamo.json")); !bytes.Equal(b, b2) {
		t.Error("second init changed dejamo.json")
	}
}

// i
func TestExplainKeyVersionUsage(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	if code, _, errs := dejamo(t, "run", "-C", repo); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, errs)
	}
	code, out, errs := dejamo(t, "explain", "-C", repo)
	if code != 0 {
		t.Fatalf("explain: exit %d\n%s", code, errs)
	}
	if !strings.Contains(out, "depends on 1 of") {
		t.Errorf("explain does not say how many files a result depends on:\n%s", out)
	}

	code, out, _ = dejamo(t, "key")
	if code != 0 || !strings.Contains(out, "public") {
		t.Errorf("key: exit %d\n%s", code, out)
	}
	code, out, _ = dejamo(t, "version")
	if code != 0 || !strings.Contains(out, version) {
		t.Errorf("version: exit %d\n%s", code, out)
	}
	code, out, _ = dejamo(t)
	if code != 0 || !strings.Contains(out, "Usage:") {
		t.Errorf("no arguments: exit %d\n%s", code, out)
	}
}
