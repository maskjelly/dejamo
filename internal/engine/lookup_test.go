package engine_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/engine"
)

// lkRecords returns the record files stored under one key.
func lkRecords(t *testing.T, repo, key string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repo, ".git", "dejamo", "store", "r", key[:2], key, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func lkKey(t *testing.T, rep *engine.Report, name string) string {
	t.Helper()
	o := outcomes(rep)[name]
	if o == nil {
		t.Fatalf("no outcome for %s:\n%s", name, describe(rep))
	}
	return o.Key
}

func lkName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".json")
}

func lkRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lkWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Name layout: r, shape (16), claim (32), time (10), signer (8).
const (
	lkClaimAt  = 1 + 16
	lkTimeAt   = lkClaimAt + 32
	lkSignerAt = lkTimeAt + 10
)

func lkPlan(t *testing.T, o engine.Options, name string) *engine.Outcome {
	t.Helper()
	o.PlanOnly = true
	rep, err := engine.Run(context.Background(), o)
	if err != nil {
		t.Fatalf("engine.Run: %v", err)
	}
	out := outcomes(rep)[name]
	if out == nil {
		t.Fatalf("no outcome for %s:\n%s", name, describe(rep))
	}
	return out
}

func TestManyResultsUnderOneKey(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "v0\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	content := func(i int) string { return fmt.Sprintf("content %d\n", i) }
	var key string
	for i := 0; i < 12; i++ {
		write(t, repo, "src/a.txt", content(i))
		rep := run(t, engine.Options{Root: repo})
		wantStatus(t, rep, "t", engine.StatusPassed)
		if k := lkKey(t, rep, "t"); key == "" {
			key = k
		} else if k != key {
			t.Fatalf("run %d: key changed with the content of a read file", i)
		}
	}
	if got := lkRecords(t, repo, key); len(got) != 12 {
		t.Errorf("%d records under the key, want 12", len(got))
	}
	for _, i := range []int{0, 5, 11} {
		write(t, repo, "src/a.txt", content(i))
		wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	}
	write(t, repo, "src/a.txt", "never seen\n")
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "src/a.txt") {
		t.Errorf("Why = %q, want src/a.txt", o.Why)
	}
}

func TestWhyNamesTheFileThatDiffersFromTheClosestResult(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "A1\n",
		"src/b.txt":   "B1\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt src/b.txt"}, nil),
	})
	run(t, engine.Options{Root: repo}) // A1 B1
	write(t, repo, "src/b.txt", "B2\n")
	run(t, engine.Options{Root: repo}) // A1 B2, the newer result

	// One file differs from the newer result, both from the older.
	write(t, repo, "src/a.txt", "A3\n")
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	if o.Why != "src/a.txt changed" {
		t.Errorf("Why = %q, want %q", o.Why, "src/a.txt changed")
	}

	// One file differs from the older result, both from the newer.
	write(t, repo, "src/b.txt", "B1\n")
	o = wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	if o.Why != "src/a.txt changed" {
		t.Errorf("closest is the older result: Why = %q, want %q", o.Why, "src/a.txt changed")
	}

	// Only b differs from the older result.
	write(t, repo, "src/a.txt", "A1\n")
	write(t, repo, "src/b.txt", "B3\n")
	o = wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	if o.Why != "src/b.txt changed" {
		t.Errorf("Why = %q, want %q", o.Why, "src/b.txt changed")
	}
}

func TestDeveloperAndCIResultsCoexist(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt": "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, map[string]any{"trust": map[string]any{
			"github":    ghRule(),
			"isolation": map[string]any{"ci": []string{"view"}},
			"deps":      map[string]any{"ci": []string{"none", "host", "setup"}},
		}}),
	})
	rep := run(t, engine.Options{Root: repo, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusPassed)
	key := lkKey(t, rep, "t")
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", Signer: &ghSigner{}, JWKS: jwks()})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if k := lkKey(t, rep, "t"); k != key {
		t.Fatalf("stage pr has another key")
	}

	files := lkRecords(t, repo, key)
	if len(files) != 2 {
		t.Fatalf("%d records under the key, want 2: %v", len(files), files)
	}
	n0, n1 := lkName(files[0]), lkName(files[1])
	if n0[:lkTimeAt] != n1[:lkTimeAt] {
		t.Errorf("letter, shape and claim differ:\n%s\n%s", n0, n1)
	}
	if n0[lkSignerAt:] == n1[lkSignerAt:] {
		t.Errorf("signer parts are equal:\n%s\n%s", n0, n1)
	}
	var ci string
	for _, f := range files {
		if decodeRecord(t, lkRead(t, f)).Sig.Alg == "github-oidc" {
			ci = f
		}
	}
	if ci == "" {
		t.Fatal("no record signed with a GitHub token")
	}

	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true, JWKS: jwks()}), "t", engine.StatusHit)
	t.Logf("local hit: tier %s", o.Tier)
	o = wantStatus(t, shared(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true, JWKS: jwks()}), "t", engine.StatusHit)
	if o.Tier != "ci" {
		t.Errorf("pr: tier %q, want ci", o.Tier)
	}

	if err := os.Remove(ci); err != nil {
		t.Fatal(err)
	}
	o = wantStatus(t, shared(t, engine.Options{Root: repo, Stage: "pr", PlanOnly: true, JWKS: jwks()}), "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "not trusted here") {
		t.Errorf("pr without the CI record: Why = %q, want the stored results are not trusted here", o.Why)
	}
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true, JWKS: jwks()}), "t", engine.StatusHit)
}

func TestPlantedRecordsNeverCount(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "A1\n",
		"src/b.txt":   "B1\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt", "u": "cat src/b.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	tKey, uKey := lkKey(t, rep, "t"), lkKey(t, rep, "u")
	t1 := lkRecords(t, repo, tKey)[0]
	t1Data := lkRead(t, t1)
	write(t, repo, "src/a.txt", "A2\n")
	write(t, repo, "src/b.txt", "B2\n")
	run(t, engine.Options{Root: repo})
	var t2 string
	for _, f := range lkRecords(t, repo, tKey) {
		if f != t1 {
			t2 = f
		}
	}
	t2Data := lkRead(t, t2)
	opts := engine.Options{Root: repo}
	if o := lkPlan(t, opts, "t"); o.Status != engine.StatusHit {
		t.Fatalf("setup: t is %s (%s)", o.Status, o.Why)
	}

	// The right name for the current files with another result's content.
	lkWrite(t, t2, t1Data)
	if o := lkPlan(t, opts, "t"); o.Status != engine.StatusMiss {
		t.Errorf("an older result under the current files' name: %s", o.Status)
	}

	// The record for the current files moved to names it does not belong
	// under: one hex digit of the claim changed; the time changed.
	lkWrite(t, t2, t2Data)
	n2 := lkName(t2)
	flip := func(s string, at int) string {
		c := byte('0')
		if s[at] == '0' {
			c = '1'
		}
		return s[:at] + string(c) + s[at+1:]
	}
	dir := filepath.Dir(t2)
	for _, planted := range []string{flip(n2, lkClaimAt+5), flip(n2, lkTimeAt+9), flip(n2, lkSignerAt+3), flip(n2, 3)} {
		if err := os.Rename(t2, filepath.Join(dir, planted+".json")); err != nil {
			t.Fatal(err)
		}
		if o := lkPlan(t, opts, "t"); o.Status != engine.StatusMiss {
			t.Errorf("record under %s: %s", planted, o.Status)
		}
		if err := os.Rename(filepath.Join(dir, planted+".json"), t2); err != nil {
			t.Fatal(err)
		}
	}
	if o := lkPlan(t, opts, "t"); o.Status != engine.StatusHit {
		t.Fatalf("restored: t is %s (%s)", o.Status, o.Why)
	}

	// Another key's record, which fits the files as they are, in u's
	// directory: t's record for src/a.txt says nothing about u. u's own
	// results are made not to apply first.
	write(t, repo, "src/b.txt", "B3\n")
	uDir := filepath.Join(repo, ".git", "dejamo", "store", "r", uKey[:2], uKey)
	lkWrite(t, filepath.Join(uDir, n2+".json"), t2Data)
	if o := lkPlan(t, opts, "u"); o.Status != engine.StatusMiss {
		t.Errorf("t's record in u's directory: u is %s", o.Status)
	}

	// Damaged files under the right name.
	for _, damaged := range [][]byte{t2Data[:len(t2Data)/2], {}, []byte("null"), []byte(`{"v":1}`)} {
		lkWrite(t, t2, damaged)
		if o := lkPlan(t, opts, "t"); o.Status != engine.StatusMiss {
			t.Errorf("damaged record (%d bytes): %s", len(damaged), o.Status)
		}
	}
	// A real run over damaged records works and stores a good one.
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if o := lkPlan(t, opts, "t"); o.Status != engine.StatusHit {
		t.Errorf("after a run over a damaged record: %s (%s)", o.Status, o.Why)
	}
}

func TestOldResultsAreForgotten(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	key := lkKey(t, rep, "t")
	files := lkRecords(t, repo, key)
	if len(files) != 1 {
		t.Fatalf("%d records", len(files))
	}
	name := lkName(files[0])
	old := fmt.Sprintf("%010x", time.Now().Add(-40*24*time.Hour).Unix())
	oldName := name[:lkTimeAt] + old + name[lkSignerAt:]
	oldPath := filepath.Join(filepath.Dir(files[0]), oldName+".json")
	if err := os.Rename(files[0], oldPath); err != nil {
		t.Fatal(err)
	}
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	// The store does not even list it: lookup finds nothing under the key.
	if !strings.Contains(o.Why, "no result yet") {
		t.Errorf("Why = %q, want no result yet (an expired name is not listed)", o.Why)
	}

	// The store promises (store.Dir.SetExpiry) that expired entries are
	// never listed, are removed from a key's directory when Put writes into
	// it, and are removed from the whole store by Flush at most once a day.
	// A real run writes the new result under the same key, so the expired
	// file goes then.
	rep = run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("expired record still in the key's directory after a Put there: %v", err)
	}
	if got := lkRecords(t, repo, key); len(got) != 1 {
		t.Errorf("%d records after the run, want 1", len(got))
	}

	// One from the future is not used either.
	files = lkRecords(t, repo, key)
	name = lkName(files[0])
	future := name[:lkTimeAt] + fmt.Sprintf("%010x", time.Now().Add(72*time.Hour).Unix()) + name[lkSignerAt:]
	if err := os.Rename(files[0], filepath.Join(filepath.Dir(files[0]), future+".json")); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
}

func TestForceRunsAgain(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	o := wantStatus(t, run(t, engine.Options{Root: repo, Force: true}), "t", engine.StatusPassed)
	if o.Why != "forced" {
		t.Errorf("Why = %q, want forced", o.Why)
	}
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	if o := lkPlan(t, engine.Options{Root: repo, Force: true}, "t"); o.Status != engine.StatusMiss {
		t.Errorf("forced plan: %s", o.Status)
	}
}

func TestConcurrentPlans(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"one": "cat src/a.txt", "two": "cat src/b.txt"}, nil),
	})
	run(t, engine.Options{Root: repo})
	var wg sync.WaitGroup
	reps := make([]*engine.Report, 8)
	errs := make([]error, 8)
	for i := range reps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = engine.Run(context.Background(), engine.Options{Root: repo, PlanOnly: true, Jobs: 2})
		}()
	}
	wg.Wait()
	for i, rep := range reps {
		if errs[i] != nil {
			t.Errorf("plan %d: %v", i, errs[i])
			continue
		}
		wantAll(t, rep, engine.StatusHit)
	}
}

func TestOlderShapeAppliesAgain(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"src/b.txt":   "b\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/*.txt"}, nil),
	})
	rep := run(t, engine.Options{Root: repo})
	wantStatus(t, rep, "t", engine.StatusPassed)
	first := rep.Outcomes[0].Record.Name()
	write(t, repo, "src/c.txt", "c\n")
	wantStatus(t, run(t, engine.Options{Root: repo}), "t", engine.StatusPassed)
	remove(t, repo, "src/c.txt")
	o := wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	if o.Record != nil && o.Record.Name() != first {
		t.Errorf("hit from %s, want the first result %s", o.Record.Name(), first)
	}
	shapes := map[string]bool{}
	for _, f := range lkRecords(t, repo, o.Key) {
		shapes[lkName(f)[1:lkClaimAt]] = true
	}
	if len(shapes) != 2 {
		t.Errorf("%d shapes under the key, want 2", len(shapes))
	}
}

// The lookup tries the 64 shapes with the newest results. Times in names are
// whole seconds and results of one second are ordered by name, so the test
// pauses twice to put the oldest six results in earlier seconds than the
// rest: the first alone, then the next five.
func TestOnlyTheNewestShapesAreTried(t *testing.T) {
	if testing.Short() {
		t.Skip("70 runs")
	}
	isolate(t)
	files := map[string]string{
		"list.txt":    "f01.txt\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat $(cat list.txt)"}, nil),
	}
	for i := 1; i <= 70; i++ {
		files[fmt.Sprintf("f%02d.txt", i)] = fmt.Sprintf("%d\n", i)
	}
	repo := newRepo(t, files)
	start := time.Now()
	var key string
	for i := 1; i <= 70; i++ {
		write(t, repo, "list.txt", fmt.Sprintf("f%02d.txt\n", i))
		rep := run(t, engine.Options{Root: repo})
		wantStatus(t, rep, "t", engine.StatusPassed)
		key = lkKey(t, rep, "t")
		if i == 1 || i == 6 {
			time.Sleep(1100 * time.Millisecond)
		}
	}
	shapes := map[string]bool{}
	for _, f := range lkRecords(t, repo, key) {
		shapes[lkName(f)[1:lkClaimAt]] = true
	}
	if len(shapes) != 70 {
		t.Fatalf("%d shapes, want 70", len(shapes))
	}
	write(t, repo, "list.txt", "f01.txt\n")
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusMiss)
	write(t, repo, "list.txt", "f10.txt\n")
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	write(t, repo, "list.txt", "f07.txt\n")
	wantStatus(t, run(t, engine.Options{Root: repo, PlanOnly: true}), "t", engine.StatusHit)
	t.Logf("70 runs and 3 plans in %v", time.Since(start))
}
