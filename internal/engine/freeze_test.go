package engine_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/engine"
)

// A run that finds every result already known never copies the work tree.
func TestNothingToRunCopiesNothing(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if rep.Tracker == "" {
		t.Errorf("first run: Tracker is empty, want the tracker that observed the task")
	}
	froze := false
	defer engine.SetBeforeFreeze(func() { froze = true })()
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusHit)
	if froze || rep.FreezeMs != 0 || rep.Tracker != "" {
		t.Errorf("second run copied the work tree: froze=%v FreezeMs=%d Tracker=%q", froze, rep.FreezeMs, rep.Tracker)
	}
	if rep.Files != 2 {
		t.Errorf("Files = %d, want 2", rep.Files)
	}
}

// What a task is recorded for is the copy it ran in, not what git's index
// said a moment earlier.
func TestFileChangedBeforeTheCopyIsWhatGetsRecorded(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"one": "cat src/a.txt", "two": "cat src/b.txt"}, nil),
	})
	wantAll(t, run(t, engine.Options{Root: repo}), engine.StatusPassed)

	// The plan sees only a.txt changed; b.txt changes before the copy.
	write(t, repo, "src/a.txt", "a2\n")
	restore := engine.SetBeforeFreeze(func() { write(t, repo, "src/b.txt", "b2\n") })
	rep := run(t, engine.Options{Root: repo})
	restore()
	wantStatus(t, rep, "one", engine.StatusPassed)
	two := wantStatus(t, rep, "two", engine.StatusPassed)
	if !strings.Contains(two.Why, "src/b.txt") {
		t.Errorf("two: Why = %q, want it to name src/b.txt", two.Why)
	}
	if log := readLog(t, two); !strings.Contains(log, "b2") {
		t.Errorf("two ran on stale content: log %q", log)
	}
	wantAll(t, run(t, engine.Options{Root: repo, PlanOnly: true}), engine.StatusHit)

	// Back to the first content: the first results apply again.
	write(t, repo, "src/a.txt", "a\n")
	write(t, repo, "src/b.txt", "b\n")
	wantAll(t, run(t, engine.Options{Root: repo, PlanOnly: true}), engine.StatusHit)
}

// A change undone before the copy leaves nothing to run.
func TestChangeUndoneBeforeTheCopyRunsNothing(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})
	write(t, repo, "src/a.txt", "a2\n")
	restore := engine.SetBeforeFreeze(func() { write(t, repo, "src/a.txt", "a\n") })
	rep := run(t, engine.Options{Root: repo})
	restore()
	o := wantStatus(t, rep, "t", engine.StatusHit)
	if o.Duration != 0 {
		t.Errorf("t ran for %v although its result was known", o.Duration)
	}
}

// Of several stored results that no longer apply, the reason given comes
// from the one closest to the current files, not from the newest.
func TestWhyComesFromTheClosestResult(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})
	write(t, repo, "src/a.txt", "a2\n")
	wantStatus(t, run(t, engine.Options{Root: repo}), "t", engine.StatusPassed)

	write(t, repo, "src/a.txt", "a\n")
	write(t, repo, "src/new.txt", "n\n")
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/ entries changed") || strings.Contains(o.Why, "a.txt") {
		t.Errorf("Why = %q, want only the changed entries of src/", o.Why)
	}
}

// Every task gets its own copy, and a run leaves no warning and no copies
// behind.
func TestRunWarnsOfNothingAndCleansUp(t *testing.T) {
	isolate(t)
	files := map[string]string{"dejamo.json": cfgJSON(t, map[string]any{
		"one":   "cat src/a.txt && echo x > made-by-one",
		"two":   "cat src/b.txt && test ! -e made-by-one",
		"three": "cat src/c.txt && test ! -e made-by-one",
	}, nil)}
	for _, n := range []string{"a", "b", "c"} {
		files["src/"+n+".txt"] = n + "\n"
	}
	repo := newRepo(t, files)
	rep := run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusPassed)
	if len(rep.Warnings) != 0 {
		t.Errorf("warnings: %q", rep.Warnings)
	}
	for _, o := range rep.Outcomes {
		if o.Read != 1 {
			t.Errorf("%s: read %d files, want 1", o.Name, o.Read)
		}
	}
	left, _ := filepath.Glob(filepath.Join(os.Getenv("DEJAMO_HOME"), "runs", "*", "r-*"))
	for _, d := range left {
		if !strings.HasSuffix(d, ".gone") {
			t.Errorf("run directory left behind: %s", d)
		}
	}
	// Only the task whose file changed runs again.
	write(t, repo, "src/b.txt", "b2\n")
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "one", engine.StatusHit)
	wantStatus(t, rep, "two", engine.StatusPassed)
	wantStatus(t, rep, "three", engine.StatusHit)
}
