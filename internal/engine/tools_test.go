package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/engine"
)

// toolPath makes a directory holding the script mytool, which prints the
// files it is given, the first entry of a private PATH. It returns the
// directory.
func toolPath(t *testing.T) string {
	t.Helper()
	dir := tempDir(t)
	tlScript(t, dir, "mytool", "#!/bin/sh\ncat \"$@\"\n")
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return dir
}

func tlScript(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// tlUpgrade changes the bytes of a program without changing what it does.
func tlUpgrade(t *testing.T, dir, name string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("# a newer version\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func tlTools(rep *engine.Report) map[string]string {
	m := map[string]string{}
	for _, p := range rep.Tools {
		m[p[0]] = p[1]
	}
	return m
}

func TestNewToolVersionRunsItsTasksAgain(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "mytool src/a.txt", "c": "cat src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusPassed)
	if tlTools(rep)["mytool"] == "" {
		t.Errorf("Tools = %v, want mytool", rep.Tools)
	}
	if _, ok := tlTools(rep)["cat"]; ok {
		t.Errorf("Tools = %v: cat is the platform's", rep.Tools)
	}
	wantAll(t, run(t, engine.Options{Root: repo, PlanOnly: true}), engine.StatusHit)

	tlUpgrade(t, bin, "mytool")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "no result yet") {
		t.Errorf("Why = %q, want no result yet", o.Why)
	}
	wantStatus(t, rep, "c", engine.StatusHit)
}

func TestPortableTaskIgnoresTools(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": map[string]any{"run": "mytool src/a.txt", "portable": true}}, nil),
	})
	wantAll(t, run(t, engine.Options{Root: repo}), engine.StatusPassed)
	tlUpgrade(t, bin, "mytool")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)
	if len(rep.Tools) != 0 {
		t.Errorf("Tools = %v, want none for a portable task", rep.Tools)
	}
}

func TestToolchainListAppliesToEveryTask(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"c": "cat src/a.txt"}, map[string]any{"toolchain": []string{"mytool"}}),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "c", engine.StatusPassed)
	if tlTools(rep)["mytool"] == "" {
		t.Errorf("Tools = %v, want mytool", rep.Tools)
	}
	tlUpgrade(t, bin, "mytool")
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "c", engine.StatusMiss)

	write(t, repo, "dejamo.json", cfgJSON(t, map[string]any{"c": "cat src/a.txt"}, map[string]any{"toolchain": []string{"mytool", "nosuchprogram"}}))
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "c", engine.StatusPassed)
	if id := tlTools(rep)["nosuchprogram"]; id != "-" {
		t.Errorf("missing listed program: id %q, want -", id)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "nosuchprogram") {
		t.Errorf("warnings %q, want one naming nosuchprogram", rep.Warnings)
	}
	// A plan does not warn.
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	if strings.Contains(strings.Join(rep.Warnings, "\n"), "nosuchprogram") {
		t.Errorf("plan warns: %q", rep.Warnings)
	}
}

func TestExpectTools(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "mytool src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	line := engine.ToolsLine(rep.Tools)
	if !strings.Contains(line, "mytool") {
		t.Fatalf("ToolsLine = %s", line)
	}
	wantAll(t, run(t, engine.Options{Root: repo, ExpectTools: line}), engine.StatusPassed)

	tlUpgrade(t, bin, "mytool")
	_, err := engine.Run(context.Background(), engine.Options{Root: repo, ExpectTools: line})
	if err == nil || !strings.Contains(err.Error(), "mytool") {
		t.Errorf("after the tool changed: err = %v, want one naming mytool", err)
	}
}

func TestNodeRule(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	tlScript(t, bin, "node", "#!/bin/sh\necho fake node\n")
	tlScript(t, bin, "pnpm", "#!/bin/sh\necho fake pnpm\n")
	tasks := map[string]any{"missing": "sometool x", "mine": "mytool src/a.txt", "pnpm": "pnpm test"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, nil),
	})
	plan := func(task string) map[string]string {
		t.Helper()
		return tlTools(run(t, engine.Options{Root: repo, PlanOnly: true, Tasks: []string{task}}))
	}
	for task, want := range map[string]bool{"missing": true, "mine": false, "pnpm": true} {
		if _, got := plan(task)["node"]; got != want {
			t.Errorf("default mounts, task %s: node keyed %v, want %v", task, got, want)
		}
	}

	// "mounts": [] falls back to the default, node_modules.
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"mounts": []string{}}))
	if _, got := plan("missing")["node"]; !got {
		t.Errorf(`"mounts": []: node not keyed for a missing program`)
	}

	// Without node_modules among the mounts nothing brings Node.js programs.
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"mounts": []string{"vendor"}}))
	for _, task := range []string{"missing", "mine", "pnpm"} {
		if _, got := plan(task)["node"]; got {
			t.Errorf("mounts without node_modules, task %s: node keyed", task)
		}
	}
	if plan("pnpm")["pnpm"] == "" {
		t.Errorf("pnpm itself not keyed")
	}
}

func TestSetupProgramsAreInEveryKey(t *testing.T) {
	isolate(t)
	bin := toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":    "a\n",
		"package.json": "{}\n",
		"dejamo.json":  cfgJSON(t, map[string]any{"c": "cat src/a.txt"}, map[string]any{"setup": "mytool package.json"}),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "c", engine.StatusPassed)
	if tlTools(rep)["mytool"] == "" {
		t.Errorf("Tools = %v, want mytool", rep.Tools)
	}
	key := rep.Outcomes[0].Key
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "c", engine.StatusHit)

	tlUpgrade(t, bin, "mytool")
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "c", engine.StatusMiss)
	if o.Key == key {
		t.Errorf("key unchanged after the setup command's program changed")
	}
}

// A directory of PATH inside the repository must not let a task run a
// program straight from the work tree: nothing would follow what that file
// says, in the view or in the key. Tasks do not get such a directory, a
// command that counted on it is told how to name the program instead, and a
// program named by its path is run from the view and seen being read.
func TestRepositoryDirectoriesOnPathAreNotSearched(t *testing.T) {
	isolate(t)
	toolPath(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"path":   `echo "PATH=$PATH"`,
			"named":  "repotool",
			"bypath": "./bin/repotool",
		}, nil),
	})
	write(t, repo, "bin/repotool", "#!/bin/sh\necho from the repository\n")
	if err := os.Chmod(filepath.Join(repo, "bin", "repotool"), 0o755); err != nil {
		t.Fatal(err)
	}
	commit(t, repo)
	inRepo := filepath.Join(repo, "bin")
	t.Setenv("PATH", inRepo+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep := run(t, engine.Options{Root: repo})
	if log := readLog(t, wantStatus(t, rep, "path", engine.StatusPassed)); strings.Contains(log, inRepo) {
		t.Errorf("the task's PATH leads into the work tree:\n%s", log)
	}
	if o := wantStatus(t, rep, "named", engine.StatusFailed); o.Exit != 127 {
		t.Errorf("a program that PATH has only inside the repository: exit %d, want 127 (not found)\n%s", o.Exit, readLog(t, o))
	}
	if !warned(rep, `a command runs "repotool"`) || !warned(rep, "bin/repotool") {
		t.Errorf("no advice on naming the program by its path: %q", rep.Warnings)
	}
	bypath := wantStatus(t, rep, "bypath", engine.StatusPassed)
	if log := readLog(t, bypath); !strings.Contains(log, "from the repository") {
		t.Errorf("program named by its path did not run:\n%s", log)
	}

	// Its content is followed: a new version runs the task that uses it,
	// and no other.
	write(t, repo, "bin/repotool", "#!/bin/sh\necho from the repository, changed\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "bypath", engine.StatusMiss)
	wantStatus(t, rep, "path", engine.StatusHit)

	// A shared stage says that the directory should not be on PATH at all.
	commit(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true})
	if !warned(rep, "take the directory out of PATH") {
		t.Errorf("shared stage with a repository directory on PATH: warnings %q", rep.Warnings)
	}
}
