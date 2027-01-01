package engine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/engine"
)

// countLines returns the number of lines in the file at path, 0 when there
// is none.
func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// setupRepo creates a repository whose setup command first runs pre and
// then installs node_modules/x/seen, a copy of package.json. Its task reads
// src/a.txt, so changing that file makes the task run, and the installed
// file.
func setupRepo(t *testing.T, pre string, extra map[string]any) string {
	t.Helper()
	cfg := map[string]any{"setup": pre + "mkdir -p node_modules/x && cp package.json node_modules/x/seen"}
	for k, v := range extra {
		cfg[k] = v
	}
	return newRepo(t, map[string]string{
		"package.json": `{"name":"p","version":"1.0.0"}`,
		".gitignore":   "node_modules\n",
		"src/a.txt":    "a\n",
		"dejamo.json":  cfgJSON(t, map[string]any{"t": "cat src/a.txt && cat node_modules/x/seen"}, cfg),
	})
}

// envDir is the directory of the environment a run used.
func envDir(t *testing.T, rep *engine.Report) string {
	t.Helper()
	if rep.Setup == nil || rep.Setup.Key == "" {
		t.Fatalf("no setup in the report:\n%s", describe(rep))
	}
	return filepath.Join(os.Getenv("DEJAMO_HOME"), "env", rep.Setup.Key)
}

func wantSetup(t *testing.T, rep *engine.Report, status string) {
	t.Helper()
	if rep.Setup == nil || rep.Setup.Status != status {
		t.Errorf("Setup = %+v, want %s\n%s", rep.Setup, status, describe(rep))
	}
}

func TestLocalStageReusesTheInstalledEnvironment(t *testing.T) {
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	repo := setupRepo(t, "echo x >> "+counter+" && ", nil)
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusPassed)

	write(t, repo, "src/a.txt", "a2\n")
	rep = run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusHit)
	if n := countLines(t, counter); n != 1 {
		t.Errorf("setup ran %d times, want 1", n)
	}
	if log := readLog(t, o); !strings.Contains(log, `"name":"p"`) || !strings.Contains(log, "a2") {
		t.Errorf("task log: %q", log)
	}
}

func TestSharedStageNeverReusesAnInstalledEnvironment(t *testing.T) {
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	repo := setupRepo(t, "echo x >> "+counter+" && ", nil)
	rep := shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusPassed)

	write(t, repo, "src/a.txt", "a2\n")
	rep = shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusPassed)
	if n := countLines(t, counter); n != 2 {
		t.Errorf("setup ran %d times, want 2", n)
	}
}

func TestSharedStageIgnoresWhatAnEarlierJobLeftInTheEnvironment(t *testing.T) {
	isolate(t)
	repo := setupRepo(t, "", nil)
	write(t, repo, "dejamo.json", cfgJSON(t,
		map[string]any{"t": "test ! -e node_modules/x/planted && cat node_modules/x/seen && cat src/a.txt"},
		map[string]any{"setup": "mkdir -p node_modules/x && cp package.json node_modules/x/seen"}))
	rep := shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)

	installed := filepath.Join(envDir(t, rep), "v", filepath.Base(repo), "node_modules", "x")
	if _, err := os.Stat(filepath.Join(installed, "seen")); err != nil {
		t.Fatalf("the installed file is not where expected: %v", err)
	}
	write(t, installed, "planted", "evil\n")

	write(t, repo, "src/a.txt", "a2\n")
	rep = shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusPassed)
}

func TestSetupHomeOutlivesEnvironmentsOnlyAtStageLocal(t *testing.T) {
	for _, stage := range []string{"local", "pr"} {
		t.Run(stage, func(t *testing.T) {
			isolate(t)
			counter := filepath.Join(tempDir(t), "again")
			repo := setupRepo(t, `test -e "$HOME/marker" && echo again >> `+counter+`; touch "$HOME/marker"; `, nil)
			runAt := func() *engine.Report {
				if stage == "local" {
					return run(t, engine.Options{Root: repo})
				}
				return shared(t, engine.Options{Root: repo, Stage: stage})
			}
			rep := runAt()
			wantStatus(t, rep, "t", engine.StatusPassed)
			first := envDir(t, rep)

			write(t, repo, "package.json", `{"name":"p","version":"1.0.1"}`)
			rep = runAt()
			wantStatus(t, rep, "t", engine.StatusPassed)
			wantSetup(t, rep, engine.StatusPassed)
			if envDir(t, rep) == first {
				t.Errorf("a changed package.json kept environment %s", first)
			}
			want := map[string]int{"local": 1, "pr": 0}[stage]
			if n := countLines(t, counter); n != want {
				t.Errorf("the second setup saw the first one's home %d times, want %d", n, want)
			}
			if stage != "local" {
				for _, d := range []string{first, envDir(t, rep)} {
					if _, err := os.Stat(filepath.Join(d, "home")); !os.IsNotExist(err) {
						t.Errorf("%s still has a home directory (%v)", d, err)
					}
				}
			}
		})
	}
}

func TestSharedStageEnvironmentIsNotTheLocalOne(t *testing.T) {
	isolate(t)
	repo := setupRepo(t, "", nil)
	keys := map[string]string{}
	for i, stage := range []string{"local", "pr", "main"} {
		write(t, repo, "src/a.txt", "a"+itoa(i)+"\n")
		var rep *engine.Report
		if stage == "local" {
			rep = run(t, engine.Options{Root: repo})
		} else {
			rep = shared(t, engine.Options{Root: repo, Stage: stage})
		}
		wantStatus(t, rep, "t", engine.StatusPassed)
		if rep.Setup == nil {
			t.Fatalf("%s: no setup", stage)
		}
		keys[stage] = rep.Setup.Key
	}
	if keys["local"] == keys["pr"] {
		t.Errorf("local and pr share environment %s", keys["local"])
	}
	if keys["pr"] != keys["main"] {
		t.Errorf("pr uses %s, main %s; want the same", keys["pr"], keys["main"])
	}
}

func TestUnusedEnvironmentsAreSweptAfterTwoWeeks(t *testing.T) {
	isolate(t)
	envs := filepath.Join(os.Getenv("DEJAMO_HOME"), "env")
	age := func(name string, days int, withOK bool) string {
		dir := filepath.Join(envs, name)
		when := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		if withOK {
			write(t, dir, "ok", "x\n")
			if err := os.Chtimes(filepath.Join(dir, "ok"), when, when); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(filepath.Join(dir, "v"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, when, when); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	old := age("old", 20, true)
	young := age("young", 5, true)
	unfinished := age("unfinished", 20, false)
	// A used environment whose directory is old but whose marker is recent.
	usedRecently := age("used", 3, true)
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(usedRecently, past, past); err != nil {
		t.Fatal(err)
	}

	repo := setupRepo(t, "", nil)
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	wantSetup(t, rep, engine.StatusPassed)

	for _, d := range []string{old, unfinished} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s was not swept (%v)", filepath.Base(d), err)
		}
	}
	for _, d := range []string{young, usedRecently} {
		if _, err := os.Stat(filepath.Join(d, "ok")); err != nil {
			t.Errorf("%s was swept: %v", filepath.Base(d), err)
		}
	}
	// The removal runs in the background; let it finish before the
	// temporary directory goes.
	deadline := time.Now().Add(5 * time.Second)
	for _, d := range []string{old, unfinished} {
		for {
			if _, err := os.Stat(d + ".gone"); os.IsNotExist(err) || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
