package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/config"
	"github.com/maskjelly/dejamo/internal/engine"
	"github.com/maskjelly/dejamo/internal/trust"
)

// 1
func TestSecondRunReusesEveryPassingTask(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"src/b.txt": "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"one": "cat src/a.txt && sleep 0.02",
			"two": "cat src/b.txt && sleep 0.02",
		}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusPassed)
	if !rep.OK() {
		t.Errorf("first run not OK:\n%s", describe(rep))
	}
	for _, o := range rep.Outcomes {
		if o.Record == nil {
			t.Errorf("%s: passed without a record", o.Name)
		}
	}
	rep = run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusHit)
	if !rep.OK() {
		t.Errorf("second run not OK:\n%s", describe(rep))
	}
	for _, o := range rep.Outcomes {
		if o.Saved <= 0 {
			t.Errorf("%s: hit with Saved = %v", o.Name, o.Saved)
		}
		if o.Record == nil {
			t.Errorf("%s: hit without Record", o.Name)
		}
	}
}

// 2
func TestChangingAReadFileMissesAndAnUnreadFileHits(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})

	write(t, repo, "src/b.txt", "b changed\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)

	write(t, repo, "src/a.txt", "a changed\n")
	rep = run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	if !strings.Contains(o.Why, "src/a.txt") || !strings.Contains(o.Why, "changed") {
		t.Errorf("Why = %q, want it to name src/a.txt and say changed", o.Why)
	}
}

// 3
func TestExistenceAncestorsNewSiblingMisses(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":      "a\n",
		"other/keep.txt": "k\n",
		"dejamo.json":    cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})

	write(t, repo, "other/new.txt", "n\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)

	write(t, repo, "src/b.txt", "b\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/") || !strings.Contains(o.Why, "entries changed") {
		t.Errorf("Why = %q, want src/ and entries changed", o.Why)
	}
}

func TestExistenceListedOnlyListedDirectoriesCount(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"cat": "cat src/a.txt", "ls": "ls src"}, map[string]any{"existence": "listed"}),
	})
	run(t, engine.Options{Root: repo})
	write(t, repo, "src/b.txt", "b\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "cat", engine.StatusHit)
	o := wantStatus(t, rep, "ls", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/") {
		t.Errorf("ls: Why = %q, want src/", o.Why)
	}
}

func TestExistenceScopeAnyNewFileMisses(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":      "a\n",
		"other/keep.txt": "k\n",
		"dejamo.json":    cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, map[string]any{"existence": "scope"}),
	})
	run(t, engine.Options{Root: repo})
	write(t, repo, "other/new.txt", "n\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)
}

// 4
func TestDeletingAReadFileMisses(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt src/b.txt || true"}, nil),
	})
	run(t, engine.Options{Root: repo})
	remove(t, repo, "src/b.txt")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/b.txt") || !strings.Contains(o.Why, "removed") {
		t.Errorf("Why = %q, want src/b.txt removed", o.Why)
	}
}

// 5
func TestEnvironmentDeclaredKeyedPassedAndUndeclared(t *testing.T) {
	isolate(t)
	t.Setenv("FOO", "one")
	t.Setenv("BAR", "x")
	t.Setenv("UNDECLARED_SECRET_XYZ", "leak")
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"t": `cat src/a.txt; echo "HOME=$HOME"; echo "HOMEFILES=$(ls -A "$HOME" | wc -l | tr -d ' ')"; env`,
		}, map[string]any{"env": []string{"FOO"}, "passEnv": []string{"BAR"}}),
	})
	rep := run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	log := readLog(t, o)
	for _, want := range []string{"FOO=one\n", "BAR=x\n", "HOMEFILES=0\n"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "UNDECLARED_SECRET_XYZ") {
		t.Errorf("undeclared variable reached the task:\n%s", log)
	}
	realHome, _ := os.UserHomeDir()
	if strings.Contains(log, "HOME="+realHome+"\n") {
		t.Errorf("task saw the real home %s", realHome)
	}

	t.Setenv("BAR", "y")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)

	t.Setenv("FOO", "two")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)
}

// 6
func TestChangedCommandAndLockfileMiss(t *testing.T) {
	isolate(t)
	files := map[string]string{
		"src/a.txt":      "a\n",
		"pnpm-lock.yaml": "lock: 1\n",
		"dejamo.json":    cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	}
	repo := newRepo(t, files)
	run(t, engine.Options{Root: repo})

	write(t, repo, "pnpm-lock.yaml", "lock: 2\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)
	write(t, repo, "pnpm-lock.yaml", "lock: 1\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)

	write(t, repo, "dejamo.json", cfgJSON(t, map[string]any{"t": "cat ./src/a.txt"}, nil))
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "no result yet") {
		t.Errorf("Why = %q, want the no result yet reason", o.Why)
	}
}

// 7
func TestFailingTaskIsNotStored(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "bad\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "grep -q ok src/a.txt || exit 3"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusFailed)
	if o.Exit != 3 {
		t.Errorf("Exit = %d, want 3", o.Exit)
	}
	if rep.OK() {
		t.Error("OK() with a failed task")
	}
	if n := len(recordFiles(t, repo)); n != 0 {
		t.Errorf("%d records stored after a failure", n)
	}
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusFailed)

	write(t, repo, "src/a.txt", "ok\n")
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if !rep.OK() {
		t.Error("not OK after fixing")
	}
}

// 8
func TestNeedsSkipsAfterFailureAndOrdersAfterSuccess(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "bad\n",
		"src/b.txt": "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"a": "sleep 0.2; grep -q ok src/a.txt",
			"b": map[string]any{"run": "cat src/b.txt", "needs": []string{"a"}},
		}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "a", engine.StatusFailed)
	wantStatus(t, rep, "b", engine.StatusSkipped)

	write(t, repo, "src/a.txt", "ok\n")
	var mu sync.Mutex
	var events []string
	rep = run(t, engine.Options{Root: repo, Progress: func(ev engine.Event) {
		if ev.Outcome != nil && (ev.Kind == "start" || ev.Kind == "done") {
			mu.Lock()
			events = append(events, ev.Kind+":"+ev.Outcome.Name)
			mu.Unlock()
		}
	}})
	wantStatus(t, rep, "a", engine.StatusPassed)
	wantStatus(t, rep, "b", engine.StatusPassed)
	idx := func(s string) int {
		for i, e := range events {
			if e == s {
				return i
			}
		}
		return -1
	}
	if da, sb := idx("done:a"), idx("start:b"); da < 0 || sb < 0 || da > sb {
		t.Errorf("b started before a was done: %v", events)
	}
}

// The longest task decides how soon a run can end, so tasks start in the
// order of how long each took the last time, whatever their names are.
func TestTasksStartLongestFirst(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"a-short": "cat src/a.txt",
			"b-long":  "cat src/a.txt && sleep 0.6",
			"c-mid":   "cat src/a.txt && sleep 0.3",
		}, nil),
	})
	wantAll(t, run(t, engine.Options{Root: repo, Jobs: 1}), engine.StatusPassed)

	started := func(o engine.Options) []string {
		var mu sync.Mutex
		var names []string
		o.Root, o.Jobs = repo, 1
		o.Progress = func(ev engine.Event) {
			if ev.Kind == "start" {
				mu.Lock()
				names = append(names, ev.Outcome.Name)
				mu.Unlock()
			}
		}
		wantAll(t, run(t, o), engine.StatusPassed)
		return names
	}
	want := "b-long c-mid a-short"
	if got := strings.Join(started(engine.Options{Force: true}), " "); got != want {
		t.Errorf("forced run started %q, want %q", got, want)
	}
	write(t, repo, "src/a.txt", "changed\n")
	if got := strings.Join(started(engine.Options{}), " "); got != want {
		t.Errorf("run after a change started %q, want %q", got, want)
	}
}

// Where a file can be copied without its access time moving, and no filter
// stops that, a result must not claim that a task read only some files.
func TestCopiesThatHideReadsMakeResultsDependOnTheWholeScope(t *testing.T) {
	isolate(t)
	defer engine.SetCopiesHideReads(true)()
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"one": "cat src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo, Isolation: "view"})
	wantAll(t, rep, engine.StatusPassed)
	if rep.Tracker != "none" {
		t.Errorf("tracker %q, want none", rep.Tracker)
	}
	write(t, repo, "src/b.txt", "changed\n")
	rep = run(t, engine.Options{Root: repo, Isolation: "view"})
	wantAll(t, rep, engine.StatusPassed)
}

// 9: split into buckets with every test file in one directory.
func TestSplitBucketsOneDirectory(t *testing.T) {
	isolate(t)
	files := map[string]string{}
	for i := 1; i <= 12; i++ {
		files["tests/t"+itoa(i)+".test"] = "case " + itoa(i) + "\n"
	}
	cfg := cfgJSON(t, map[string]any{
		"test": map[string]any{"run": "cat", "split": map[string]any{"files": []string{"tests/*.test"}, "buckets": 4}},
	}, nil)
	files["dejamo.json"] = cfg
	repo := newRepo(t, files)
	rep := run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusPassed)
	nInst := len(rep.Outcomes)

	// Editing one file re-runs only its bucket.
	holder := instanceOf(t, cfg, repo, "tests/t5.test")
	write(t, repo, "tests/t5.test", "changed\n")
	rep = run(t, engine.Options{Root: repo})
	for _, o := range rep.Outcomes {
		want := engine.StatusHit
		if o.Name == holder {
			want = engine.StatusPassed
		}
		if o.Status != want {
			t.Errorf("after edit: %s is %s, want %s\n%s", o.Name, o.Status, want, describe(rep))
		}
	}

	// Adding a file: every bucket read a file in tests/, so with the default
	// "ancestors" rule every bucket depends on the listing of tests/ and all
	// of them miss. This pins that product behaviour.
	write(t, repo, "tests/t13.test", "case 13\n")
	newHolder := instanceOf(t, cfg, repo, "tests/t13.test")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	for _, o := range rep.Outcomes {
		if o.Status != engine.StatusMiss {
			t.Errorf("after add: %s is %s, want miss (tests/ listing changed)", o.Name, o.Status)
			continue
		}
		if o.Name == newHolder {
			if !strings.Contains(o.Why, "no result yet") {
				t.Errorf("%s (gained the file): Why %q", o.Name, o.Why)
			}
		} else if !strings.Contains(o.Why, "tests/ entries changed") {
			t.Errorf("%s: Why %q, want tests/ entries changed", o.Name, o.Why)
		}
	}
	if len(rep.Outcomes) < nInst {
		t.Errorf("instances shrank: %d -> %d", nInst, len(rep.Outcomes))
	}
}

// 9: with existence "listed", a file added to a shared directory re-runs
// only the bucket it lands in.
func TestSplitBucketsListedExistence(t *testing.T) {
	isolate(t)
	files := map[string]string{}
	for i := 1; i <= 12; i++ {
		files["tests/t"+itoa(i)+".test"] = "case " + itoa(i) + "\n"
	}
	cfg := cfgJSON(t, map[string]any{
		"test": map[string]any{"run": "cat", "split": map[string]any{"files": []string{"tests/*.test"}, "buckets": 4}},
	}, map[string]any{"existence": "listed"})
	files["dejamo.json"] = cfg
	repo := newRepo(t, files)
	run(t, engine.Options{Root: repo})
	write(t, repo, "tests/t13.test", "case 13\n")
	newHolder := instanceOf(t, cfg, repo, "tests/t13.test")
	rep := run(t, engine.Options{Root: repo})
	for _, o := range rep.Outcomes {
		want := engine.StatusHit
		if o.Name == newHolder {
			want = engine.StatusPassed
		}
		if o.Status != want {
			t.Errorf("%s is %s, want %s\n%s", o.Name, o.Status, want, describe(rep))
		}
	}
}

// 9: one directory per test file.
func TestSplitSeparateDirectories(t *testing.T) {
	isolate(t)
	files := map[string]string{}
	for i := 1; i <= 12; i++ {
		files["tests/t"+itoa(i)+"/case.test"] = "case " + itoa(i) + "\n"
	}
	cfg := cfgJSON(t, map[string]any{
		"test": map[string]any{"run": "cat", "split": map[string]any{"files": []string{"tests/**/*.test"}, "buckets": 4}},
		"each": map[string]any{"run": "cat", "split": map[string]any{"files": []string{"tests/**/*.test"}, "by": "file"}},
	}, nil)
	files["dejamo.json"] = cfg
	repo := newRepo(t, files)
	rep := run(t, engine.Options{Root: repo})
	wantAll(t, rep, engine.StatusPassed)

	// Edit one file: only its bucket and its per-file instance re-run.
	write(t, repo, "tests/t5/case.test", "changed\n")
	bucket := instanceOf(t, cfg, repo, "tests/t5/case.test")
	rep = run(t, engine.Options{Root: repo})
	for _, o := range rep.Outcomes {
		want := engine.StatusHit
		if o.Name == bucket || o.Name == "each[tests/t5/case.test]" {
			want = engine.StatusPassed
		}
		if o.Status != want {
			t.Errorf("after edit: %s is %s, want %s\n%s", o.Name, o.Status, want, describe(rep))
		}
	}

	// Add a file next to t3's: re-run the bucket it lands in and whatever
	// read a file in tests/t3/ (its listing changed); everything else hits.
	write(t, repo, "tests/t3/extra.test", "extra\n")
	gain := instanceOf(t, cfg, repo, "tests/t3/extra.test")
	neighbour := instanceOf(t, cfg, repo, "tests/t3/case.test")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	for _, o := range rep.Outcomes {
		want := engine.StatusHit
		switch o.Name {
		case gain, neighbour, "each[tests/t3/case.test]", "each[tests/t3/extra.test]":
			want = engine.StatusMiss
		}
		if o.Status != want {
			t.Errorf("after add: %s is %s, want %s\n%s", o.Name, o.Status, want, describe(rep))
		}
	}
}

// instanceOf names the bucket instance of task "test" that holds path in the
// current work tree.
func instanceOf(t *testing.T, cfgText, repo, path string) string {
	t.Helper()
	cfg, err := config.Parse([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	filepath.Walk(repo, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() && fi.Name() == ".git" {
			return filepath.SkipDir
		}
		if !fi.IsDir() {
			rel, _ := filepath.Rel(repo, p)
			paths = append(paths, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(paths)
	insts, err := cfg.Instances([]string{"test"}, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range insts {
		for _, f := range in.Files {
			if f == path {
				return in.Name
			}
		}
	}
	t.Fatalf("no instance holds %s", path)
	return ""
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// 10
func TestScopeHidesFilesOutsideItAndIgnoredFiles(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"other/x.txt": "x\n",
		".gitignore":  "secret.txt\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"outside": map[string]any{"run": "cat src/a.txt && cat other/x.txt", "scope": []string{"src"}},
			"inside":  map[string]any{"run": "cat src/a.txt", "scope": []string{"src"}},
			"ignored": "cat secret.txt",
		}, nil),
	})
	write(t, repo, "secret.txt", "secret\n")
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "inside", engine.StatusPassed)
	o := wantStatus(t, rep, "outside", engine.StatusFailed)
	if o.Status == engine.StatusFailed && !strings.Contains(readLog(t, o), "No such file") {
		t.Errorf("outside log: %s", readLog(t, o))
	}
	wantStatus(t, rep, "ignored", engine.StatusFailed)
}

// 11: tampered records.
func TestTamperedRecordIsNotReused(t *testing.T) {
	cases := map[string]func(t *testing.T, path string, doc map[string]any){
		"duration": func(t *testing.T, path string, doc map[string]any) {
			res := doc["result"].(map[string]any)
			res["durationMs"] = res["durationMs"].(float64) + 1000
			writeJSON(t, path, doc)
		},
		"manifest-entry": func(t *testing.T, path string, doc map[string]any) {
			m := doc["manifest"].(map[string]any)
			files := m["files"].([]any)
			f := files[0].([]any)
			f[2] = strings.Repeat("0", len(f[2].(string)))
			writeJSON(t, path, doc)
		},
		// The manifest is emptied and the file renamed to the new record id,
		// so only the signature stands between it and a false hit.
		"manifest-renamed": func(t *testing.T, path string, doc map[string]any) {
			m := doc["manifest"].(map[string]any)
			m["files"] = []any{}
			m["dirs"] = []any{}
			b, _ := json.Marshal(doc)
			rec := decodeRecord(t, b)
			os.Remove(path)
			writeJSON(t, filepath.Join(filepath.Dir(path), rec.ID()+".json"), doc)
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			repo := newRepo(t, map[string]string{
				"src/a.txt":   "a\n",
				"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
			})
			run(t, engine.Options{Root: repo})
			recs := recordFiles(t, repo)
			if len(recs) != 1 {
				t.Fatalf("%d records, want 1", len(recs))
			}
			b, err := os.ReadFile(recs[0])
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatal(err)
			}
			tamper(t, recs[0], doc)
			rep := run(t, engine.Options{Root: repo})
			wantStatus(t, rep, "t", engine.StatusPassed)
		})
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 11: records signed by another key.
func TestRecordFromAnotherKeyNeedsTrustKeys(t *testing.T) {
	keyA := isolate(t)
	keyB := filepath.Join(t.TempDir(), "b.json")
	kb, err := trust.LoadOrCreateKey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, nil),
	})
	t.Setenv("DEJAMO_KEY_FILE", keyB)
	run(t, engine.Options{Root: repo})

	t.Setenv("DEJAMO_KEY_FILE", keyA)
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "unknown key") {
		t.Errorf("Why = %q, want unknown key", o.Why)
	}

	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{
		"trust": map[string]any{"keys": []any{map[string]any{"name": "b", "public": kb.PublicString(), "tier": "dev"}}},
	}))
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	o = wantStatus(t, rep, "t", engine.StatusHit)
	if o.Tier != "dev" {
		t.Errorf("Tier = %q, want dev", o.Tier)
	}
	rep = shared(t, engine.Options{Root: repo, PlanOnly: true, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusMiss)
}

// 12
func TestStagePRWithoutIDTokenKeepsResultsLocal(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	rep := shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if !rep.OK() {
		t.Error("not OK")
	}
	found := false
	for _, w := range rep.Warnings {
		if strings.Contains(w, "stay on this machine") {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings %q lack 'stay on this machine'", rep.Warnings)
	}
	rep = shared(t, engine.Options{Root: repo, Stage: "pr"})
	wantStatus(t, rep, "t", engine.StatusPassed)
}

// 13
func TestGitHubTokensRejectedForViewIsolationByDefault(t *testing.T) {
	isolate(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, map[string]any{"trust": map[string]any{"github": ghRule()}}),
	})
	rep := shared(t, engine.Options{Root: repo, Stage: "pr", Signer: &ghSigner{}, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if rep.Isolation != "view" {
		t.Logf("isolation is %q", rep.Isolation)
	}
	if len(rep.Warnings) > 0 {
		t.Logf("warnings: %q", rep.Warnings)
	}
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true, JWKS: jwks()})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "isolation") {
		t.Errorf("Why = %q, want it to mention isolation", o.Why)
	}

	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"trust": map[string]any{
		"github":    ghRule(),
		"isolation": map[string]any{"ci": []string{"view"}},
		"deps":      map[string]any{"ci": []string{"none", "host", "setup"}},
	}}))
	for _, stage := range []string{"pr", "queue", "main"} {
		rep = shared(t, engine.Options{Root: repo, Stage: stage, PlanOnly: true, JWKS: jwks()})
		o := wantStatus(t, rep, "t", engine.StatusHit)
		if o.Status == engine.StatusHit && o.Tier != "ci" {
			t.Errorf("%s: tier %q", stage, o.Tier)
		}
	}
}

func TestGitHubTokenFromUntrustedWorkflowIsNotReused(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, map[string]any{"trust": map[string]any{
			"github":    ghRule(),
			"isolation": map[string]any{"ci": []string{"view"}},
			"deps":      map[string]any{"ci": []string{"none", "host", "setup"}},
		}}),
	})
	bad := &ghSigner{workflow: "owner/name/.github/workflows/dejamo.yml@refs/pull/7/merge"}
	rep := shared(t, engine.Options{Root: repo, Stage: "pr", Signer: bad, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusPassed)
	for _, stage := range []string{"pr", "local"} {
		opts := engine.Options{Root: repo, Stage: stage, PlanOnly: true, JWKS: jwks()}
		if stage == "local" {
			rep = run(t, opts)
		} else {
			rep = shared(t, opts)
		}
		o := wantStatus(t, rep, "t", engine.StatusMiss)
		if !strings.Contains(o.Why, "workflow") {
			t.Errorf("%s: Why = %q, want workflow not trusted", stage, o.Why)
		}
	}
}

// 14
func TestPolicyRevIgnoresWorkTreeTrust(t *testing.T) {
	keyA := isolate(t)
	keyB := filepath.Join(t.TempDir(), "b.json")
	kb, err := trust.LoadOrCreateKey(keyB)
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, map[string]any{"trust": map[string]any{"github": ghRule()}}),
	})
	// A record by another key, and one by a GitHub token under view
	// isolation.
	t.Setenv("DEJAMO_KEY_FILE", keyB)
	run(t, engine.Options{Root: repo})
	t.Setenv("DEJAMO_KEY_FILE", keyA)
	write(t, repo, "src/a.txt", "a2\n")
	commit(t, repo)
	shared(t, engine.Options{Root: repo, Stage: "pr", Signer: &ghSigner{}, JWKS: jwks()})
	write(t, repo, "src/a.txt", "a\n")
	commit(t, repo)

	// The work tree now trusts key B.
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"trust": map[string]any{
		"github": ghRule(),
		"keys":   []any{map[string]any{"public": kb.PublicString(), "tier": "dev"}},
	}}))
	rep := run(t, engine.Options{Root: repo, PlanOnly: true, PolicyRev: "HEAD"})
	wantStatus(t, rep, "t", engine.StatusMiss)
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)

	// The work tree now loosens isolation for the ci tier.
	write(t, repo, "src/a.txt", "a2\n")
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"trust": map[string]any{
		"github":    ghRule(),
		"isolation": map[string]any{"ci": []string{"view"}},
		"deps":      map[string]any{"ci": []string{"none", "host", "setup"}},
	}}))
	rep = run(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true, PolicyRev: "HEAD", JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusMiss)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusHit)
}

// 15
func TestPolicyRevRefusesNewEnvironmentVariables(t *testing.T) {
	isolate(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, map[string]any{"env": []string{"OLDVAR"}}),
	})
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, map[string]any{"env": []string{"OLDVAR", "NEWVAR"}}))
	_, err := engine.Run(context.Background(), engine.Options{Root: repo, PlanOnly: true, PolicyRev: "HEAD"})
	if err == nil || !strings.Contains(err.Error(), "NEWVAR") {
		t.Errorf("err = %v, want one naming NEWVAR", err)
	}
	if _, err := engine.Run(context.Background(), engine.Options{Root: repo, PlanOnly: true}); err != nil {
		t.Errorf("without PolicyRev: %v", err)
	}
}

func TestCredentialVariablesCanNeverBeDeclared(t *testing.T) {
	isolate(t)
	for _, c := range []struct{ field, name string }{
		{"env", "GITHUB_TOKEN"}, {"passEnv", "GITHUB_TOKEN"},
		{"env", "ACTIONS_ID_TOKEN_REQUEST_TOKEN"}, {"passEnv", "ACTIONS_ID_TOKEN_REQUEST_TOKEN"},
		{"env", "DEJAMO_KEY_FILE"}, {"passEnv", "DEJAMO_KEY_FILE"}, {"task", "DEJAMO_KEY_FILE"},
	} {
		t.Run(c.field+"_"+c.name, func(t *testing.T) {
			tasks := map[string]any{"t": "cat src/a.txt"}
			extra := map[string]any{}
			if c.field == "task" {
				tasks["t"] = map[string]any{"run": "cat src/a.txt", "env": []string{c.name}}
			} else {
				extra[c.field] = []string{c.name}
			}
			repo := newRepo(t, map[string]string{"src/a.txt": "a\n", "dejamo.json": cfgJSON(t, tasks, extra)})
			_, err := engine.Run(context.Background(), engine.Options{Root: repo, PlanOnly: true})
			if err == nil || !strings.Contains(err.Error(), c.name) {
				t.Errorf("err = %v, want one naming %s", err, c.name)
			}
		})
	}
}

// 16
func TestShardsSplitMissingTasksDisjointly(t *testing.T) {
	isolate(t)
	tasks := map[string]any{}
	files := map[string]string{}
	for i := 1; i <= 6; i++ {
		files["src/f"+itoa(i)+".txt"] = itoa(i) + "\n"
		tasks["t"+itoa(i)] = "cat src/f" + itoa(i) + ".txt"
	}
	files["dejamo.json"] = cfgJSON(t, tasks, nil)
	seed := newRepo(t, files)
	bare := tempDir(t)
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	git(t, seed, "remote", "add", "origin", bare)
	git(t, seed, "push", "-q", "origin", "main")
	// Two CI jobs on the same commit, each with its own checkout.
	cloneA, cloneB := tempDir(t), tempDir(t)
	git(t, cloneA, "clone", "-q", bare, ".")
	git(t, cloneB, "clone", "-q", bare, ".")
	stores := []string{"git:origin"}
	ran := map[string]int{}
	for i, clone := range []string{cloneA, cloneB} {
		rep := run(t, engine.Options{Root: clone, Shard: i + 1, ShardN: 2, Stores: stores})
		for _, o := range rep.Outcomes {
			switch o.Status {
			case engine.StatusPassed:
				ran[o.Name]++
			case engine.StatusOther:
			case engine.StatusHit:
				// The second shard sees what the first one already published.
				if i == 0 {
					t.Errorf("shard 1: %s is a hit before anything ran\n%s", o.Name, describe(rep))
				}
			default:
				t.Errorf("shard %d: %s is %s\n%s", i+1, o.Name, o.Status, describe(rep))
			}
		}
		if !rep.OK() {
			t.Errorf("shard %d not OK", i+1)
		}
	}
	if len(ran) != 6 {
		t.Errorf("shards ran %v, want all 6 tasks", ran)
	}
	for n, c := range ran {
		if c != 1 {
			t.Errorf("%s ran %d times", n, c)
		}
	}
	rep := run(t, engine.Options{Root: seed, PlanOnly: true, Stores: stores})
	wantAll(t, rep, engine.StatusHit)
	if c := rep.Counts()[engine.StatusHit]; c != 6 {
		t.Errorf("%d hits, want 6", c)
	}
}

// 17
func TestTreePlanning(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"a":      "cat src/a.txt",
			"b":      "cat lib/b.txt",
			"marker": "cat lib/b.txt; touch \"$TMPDIR/../../../../ran-marker\"",
		}, nil),
	})
	run(t, engine.Options{Root: repo})
	rep := run(t, engine.Options{Root: repo, TreeRev: "HEAD"})
	wantAll(t, rep, engine.StatusHit)

	write(t, repo, "src/a.txt", "a2\n")
	write(t, repo, "lib/b.txt", "b2\n")
	git(t, repo, "add", "src/a.txt")
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "a")
	git(t, repo, "checkout", "-q", "--", "lib/b.txt")
	rep = run(t, engine.Options{Root: repo, TreeRev: "HEAD"})
	wantStatus(t, rep, "a", engine.StatusMiss)
	wantStatus(t, rep, "b", engine.StatusHit)
	wantStatus(t, rep, "marker", engine.StatusHit)

	// The work tree changes lib/b.txt; the plan of HEAD must not care, and
	// must execute nothing.
	write(t, repo, "lib/b.txt", "b3\n")
	rep = run(t, engine.Options{Root: repo, TreeRev: "HEAD", Force: true})
	for _, o := range rep.Outcomes {
		if o.Status != engine.StatusHit && o.Status != engine.StatusMiss {
			t.Errorf("%s: plan-only status %s", o.Name, o.Status)
		}
		if o.LogPath != "" {
			t.Errorf("%s: plan-only run has a log %s", o.Name, o.LogPath)
		}
	}
	if !rep.PlanOnly {
		t.Error("TreeRev report is not PlanOnly")
	}
}

// 18
func TestSharingThroughGitRemote(t *testing.T) {
	isolate(t)
	keyA := filepath.Join(t.TempDir(), "a.json")
	keyB := filepath.Join(t.TempDir(), "b.json")
	ka, err := trust.LoadOrCreateKey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	seed := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"lib/b.txt": "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"a": "cat src/a.txt", "b": "cat lib/b.txt"}, map[string]any{
			"trust": map[string]any{"keys": []any{map[string]any{"name": "clone-a", "public": ka.PublicString(), "tier": "dev"}}},
		}),
	})
	bare := tempDir(t)
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	git(t, seed, "remote", "add", "origin", bare)
	git(t, seed, "push", "-q", "origin", "main")
	cloneA, cloneB := tempDir(t), tempDir(t)
	git(t, cloneA, "clone", "-q", bare, ".")
	git(t, cloneB, "clone", "-q", bare, ".")
	stores := []string{"git:origin"}

	t.Setenv("DEJAMO_KEY_FILE", keyA)
	rep := run(t, engine.Options{Root: cloneA, Stores: stores})
	wantAll(t, rep, engine.StatusPassed)
	if len(rep.Warnings) > 0 {
		t.Errorf("warnings: %q", rep.Warnings)
	}

	t.Setenv("DEJAMO_KEY_FILE", keyB)
	rep = run(t, engine.Options{Root: cloneB, Stores: stores, PlanOnly: true})
	wantAll(t, rep, engine.StatusHit)
	for _, o := range rep.Outcomes {
		if o.Tier != "dev" {
			t.Errorf("%s: tier %q, want dev", o.Name, o.Tier)
		}
	}
	// Without the shared store clone B knows nothing.
	rep = run(t, engine.Options{Root: cloneB, PlanOnly: true})
	wantAll(t, rep, engine.StatusMiss)
}

// 19
func TestInputsScopeKeysOnEveryFile(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"src/b.txt": "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{
			"scoped":   map[string]any{"run": "cat src/a.txt", "scope": []string{"src"}, "inputs": "scope"},
			"observed": map[string]any{"run": "cat src/a.txt", "scope": []string{"src"}},
		}, nil),
	})
	run(t, engine.Options{Root: repo})
	write(t, repo, "src/b.txt", "b2\n")
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	o := wantStatus(t, rep, "scoped", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/b.txt") {
		t.Errorf("Why = %q, want src/b.txt", o.Why)
	}
	wantStatus(t, rep, "observed", engine.StatusHit)
}

// 20
func TestHostMounts(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":      "a\n",
		".gitignore":     "node_modules\n",
		"pnpm-lock.yaml": "lock: 1\n",
		"dejamo.json":    cfgJSON(t, map[string]any{"t": "cat src/a.txt ./node_modules/pkg/index.js"}, nil),
	})
	write(t, repo, "node_modules/pkg/index.js", "module.exports = 1\n")
	rep := run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	if !strings.Contains(readLog(t, o), "module.exports = 1") {
		t.Errorf("log: %s", readLog(t, o))
	}
	if rep.Deps != "host" {
		t.Errorf("Deps = %q, want host", rep.Deps)
	}
	write(t, repo, "node_modules/pkg/index.js", "module.exports = 2\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)
	write(t, repo, "pnpm-lock.yaml", "lock: 2\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)
}

func TestNoMountsMeansDepsNone(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if rep.Deps != "none" {
		t.Errorf("Deps = %q, want none", rep.Deps)
	}
}

// 21
func TestSetupInstallsDependenciesOutsideTheWorkTree(t *testing.T) {
	isolate(t)
	tasks := map[string]any{
		"seen": "cat node_modules/x/seen",
		"a":    "cat src/a.txt",
		"b":    "cat lib/b.txt",
	}
	setup := "mkdir -p node_modules/x && cp package.json node_modules/x/seen"
	repo := newRepo(t, map[string]string{
		"package.json": `{"name":"p","version":"1.0.0"}`,
		".gitignore":   "node_modules\n",
		"src/a.txt":    "a\n",
		"lib/b.txt":    "b\n",
		"dejamo.json":  cfgJSON(t, tasks, map[string]any{"setup": setup}),
	})
	rep := run(t, engine.Options{Root: repo, Deps: "setup"})
	wantAll(t, rep, engine.StatusPassed)
	if rep.Setup == nil || rep.Setup.Status != engine.StatusPassed {
		t.Errorf("Setup = %+v, want passed", rep.Setup)
	}
	if rep.Deps != "setup" {
		t.Errorf("Deps = %q, want setup", rep.Deps)
	}
	if o := outcomes(rep)["seen"]; o != nil && o.LogPath != "" && !strings.Contains(readLog(t, o), `"name":"p"`) {
		t.Errorf("seen log: %s", readLog(t, o))
	}
	if _, err := os.Stat(filepath.Join(repo, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("work tree got node_modules (err %v)", err)
	}

	write(t, repo, "src/a.txt", "a2\n")
	rep = run(t, engine.Options{Root: repo, Deps: "setup"})
	if rep.Setup == nil || rep.Setup.Status != engine.StatusHit {
		t.Errorf("Setup = %+v, want hit", rep.Setup)
	}
	wantStatus(t, rep, "a", engine.StatusPassed)
	wantStatus(t, rep, "b", engine.StatusHit)
	wantStatus(t, rep, "seen", engine.StatusHit)

	write(t, repo, "package.json", `{"name":"p","version":"1.0.1"}`)
	rep = run(t, engine.Options{Root: repo, Deps: "setup", PlanOnly: true})
	wantAll(t, rep, engine.StatusMiss)
}

func TestFailingSetupErrorsEveryTaskThatHadToRun(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"package.json": `{"name":"p"}`,
		"src/a.txt":    "a\n",
		"dejamo.json":  cfgJSON(t, map[string]any{"a": "cat src/a.txt", "b": "true"}, map[string]any{"setup": "echo nope; exit 4"}),
	})
	rep := run(t, engine.Options{Root: repo, Deps: "setup"})
	wantAll(t, rep, engine.StatusError)
	if rep.OK() {
		t.Error("OK() after a failed setup")
	}
	if rep.Setup == nil || rep.Setup.Status != engine.StatusFailed || rep.Setup.Exit != 4 {
		t.Errorf("Setup = %+v, want failed with exit 4", rep.Setup)
	}
}

// 22
func TestTimeoutStopsTheTask(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"dejamo.json": cfgJSON(t, map[string]any{"slow": map[string]any{"run": "sleep 30", "timeout": "1s"}}, nil),
	})
	start := time.Now()
	rep := run(t, engine.Options{Root: repo})
	if el := time.Since(start); el > 8*time.Second {
		t.Errorf("took %v", el)
	}
	o := wantStatus(t, rep, "slow", engine.StatusFailed)
	if o.Exit != 124 {
		t.Errorf("Exit = %d, want 124", o.Exit)
	}
}

// 23
func TestCommittedSymlinkIsFollowedAndTracked(t *testing.T) {
	isolate(t)
	repo := tempDir(t)
	git(t, repo, "init", "-q", "-b", "main")
	write(t, repo, "src/a.txt", "a\n")
	write(t, repo, "dejamo.json", cfgJSON(t, map[string]any{"t": "cat link.txt"}, nil))
	if err := os.Symlink("src/a.txt", filepath.Join(repo, "link.txt")); err != nil {
		t.Fatal(err)
	}
	commit(t, repo)
	rep := run(t, engine.Options{Root: repo})
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	if o.Status == engine.StatusPassed && !strings.Contains(readLog(t, o), "a") {
		t.Errorf("log: %q", readLog(t, o))
	}
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)
	write(t, repo, "src/a.txt", "a2\n")
	rep = run(t, engine.Options{Root: repo, PlanOnly: true})
	o = wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/a.txt") {
		t.Errorf("Why = %q, want src/a.txt", o.Why)
	}
}

// 24: two runs at once in one process. The signing key exists already, so
// only the runs' own directories and the store can collide.
func TestConcurrentRunsLeaveAConsistentStore(t *testing.T) {
	key := isolate(t)
	if _, err := trust.LoadOrCreateKey(key); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		concurrentRuns(t)
	}
}

// 24: two first runs at once on a machine without a signing key must end up
// with one key, and with records that key can verify.
func TestConcurrentFirstRunsAgreeOnOneSigningKey(t *testing.T) {
	isolate(t)
	for range 3 {
		t.Setenv("DEJAMO_KEY_FILE", filepath.Join(t.TempDir(), "key.json"))
		concurrentRuns(t)
	}
}

func concurrentRuns(t *testing.T) {
	t.Helper()
	if os.Getenv("GIT_CONFIG_GLOBAL") == "" {
		isolate(t)
	}
	tasks := map[string]any{}
	files := map[string]string{}
	for i := 1; i <= 4; i++ {
		files["src/f"+itoa(i)+".txt"] = itoa(i) + "\n"
		tasks["t"+itoa(i)] = "cat src/f" + itoa(i) + ".txt"
	}
	files["dejamo.json"] = cfgJSON(t, tasks, nil)
	repo := newRepo(t, files)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	reps := make([]*engine.Report, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = engine.Run(context.Background(), engine.Options{Root: repo, Jobs: 4})
		}()
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Errorf("run %d: %v", i, errs[i])
			continue
		}
		if !reps[i].OK() {
			t.Errorf("run %d not OK:\n%s", i, describe(reps[i]))
		}
	}
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantAll(t, rep, engine.StatusHit)
}

// The default policy must accept, for the ci tier, dependencies that dejamo's
// own setup command installed: that is the origin the trust package calls
// good enough. Only the isolation rule is loosened here (macOS has no
// namespaces); the deps rule is left at its default.
func TestDefaultDepsRuleAcceptsDependenciesFromSetup(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"package.json": `{"name":"p"}`,
		".gitignore":   "node_modules\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat node_modules/x/seen"}, map[string]any{
			"setup": "mkdir -p node_modules/x && cp package.json node_modules/x/seen",
			"trust": map[string]any{"github": ghRule(), "isolation": map[string]any{"ci": []string{"view"}}},
		}),
	})
	rep := shared(t, engine.Options{Root: repo, Stage: "pr", Deps: "setup", Signer: &ghSigner{}, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if rep.Deps != "setup" {
		t.Fatalf("Deps = %q", rep.Deps)
	}
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", Deps: "setup", PlanOnly: true, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusHit)
}
