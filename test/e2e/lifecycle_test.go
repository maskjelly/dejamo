//go:build e2e

package e2e

// The central claim, end to end: a change's checks run once per distinct
// content across the developer's machine, the pull request, the merge queue
// and main, and every later stage reuses only records it can trust.
//
// Platform variants (see lcVariant): on Linux the CI jobs run with
// --isolation ns under the default policy, so the ci tier's real
// requirements apply. macOS has no namespace isolation; there the CI jobs run
// with --isolation view and main's policy adds "isolation": {"ci": ["view"]}.
// Signing (token requests) and verification (key set downloads, claim checks)
// go through the same HTTP path on both.

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// lcRow is one stage of the walk-through, as measured.
type lcRow struct {
	label     string
	stage     string
	where     string
	isolation string
	ran       []string
	reused    int
	total     int
	wall      time.Duration // the dejamo invocation, including store fetch and push
	forced    time.Duration // the same invocation with --force and no store
}

func TestLifecycleWalkthrough(t *testing.T) {
	t.Logf("variant: %s", lcVariant())
	iss := lcNewIssuer(t)
	w := lcNewWorld(t, iss, lcTasks, lcFiles, lcPolicy(iss))
	all := []string{"test-a", "test-b", "test-c", "test-d", "test-e", "test-f"}
	var rows []lcRow

	// forced measures the same invocation without reuse: every task runs,
	// nothing is published.
	forced := func(dir string, env []string, args []string) time.Duration {
		t.Helper()
		var keep []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--store" {
				i++
				continue
			}
			keep = append(keep, args[i])
		}
		o := lcDejamo(t, newMachine(t), dir, env, append(keep, "--force")...)
		if got := o.with("passed"); !reflect.DeepEqual(got, all) || o.res.Code != 0 {
			t.Fatalf("forced run: passed %v, exit %d\n%s", got, o.res.Code, o.res.Stderr)
		}
		return o.elapsed
	}
	ciStage := func(label, stage, dir string, wantRan []string) lcOutcome {
		t.Helper()
		o := w.ci(t, dir, stage, nil)
		if o.res.Code != 0 || !o.rep.OK {
			t.Fatalf("%s: exit %d\n%s\n%s", label, o.res.Code, o.res.Stdout, o.res.Stderr)
		}
		if o.rep.Isolation != "" && o.rep.Isolation != lcIsolation() {
			t.Fatalf("%s: isolation %q", label, o.rep.Isolation)
		}
		if got := o.with("passed"); !reflect.DeepEqual(got, wantRan) {
			t.Fatalf("%s: ran %v, want %v\n%s", label, got, wantRan, o.res.Stdout)
		}
		for _, tk := range o.rep.Tasks {
			if tk.Status == "hit" && tk.Tier != "ci" {
				t.Fatalf("%s: %s reused a record of tier %q (%s)", label, tk.Name, tk.Tier, tk.Signer)
			}
		}
		if len(o.rep.Warnings) > 0 {
			t.Fatalf("%s: warnings %v", label, o.rep.Warnings)
		}
		env := w.iss.job(t, &lcJob{claims: w.iss.trustedClaims(stage, "0000000000000000000000000000000000000000")})
		rows = append(rows, lcRow{label: label, stage: stage, where: "CI job: fresh clone, empty dejamo home, signs with ID token", isolation: lcIsolation(),
			ran: o.with("passed"), reused: len(o.with("hit")), total: len(o.rep.Tasks), wall: o.elapsed, forced: forced(dir, env, lcCIArgs("run"))})
		return o
	}

	// 1. main already has records: its push job ran everything once.
	mainDir := w.clone(t, "main")
	ciStage("main before the change (push)", "main", mainDir, all)
	for _, s := range w.records(t) {
		if s.rec.Sig == nil || s.rec.Sig.Alg != "github-oidc" {
			t.Fatalf("record %s is not signed with an ID token: %+v", s.path, s.rec.Sig)
		}
	}
	tokens, jwks := iss.counts()
	if tokens < len(all) {
		t.Fatalf("token service issued %d tokens for %d records", tokens, len(all))
	}

	// 2. The developer edits the shared file on a branch. test-a, b and c
	// read it; the other three are reused from CI's records, verified on the
	// laptop through the issuer's key set.
	dev := newMachine(t)
	devDir := w.clone(t, "main")
	git(t, devDir, "checkout", "-q", "-b", "feature")
	// The edit changes the file's size: a same-size edit made within the
	// second git wrote the index can go unseen (see
	// TestLifecycleSameSecondEditIsSeen).
	writeFile(t, devDir, "shared/common.txt", "common v2, longer\n")
	local := lcDejamo(t, dev, devDir, nil, "run", "--store", "git:origin")
	if local.res.Code != 0 || local.rep.Stage != "local" {
		t.Fatalf("local: exit %d stage %q\n%s", local.res.Code, local.rep.Stage, local.res.Stderr)
	}
	if got, want := local.with("passed"), []string{"test-a", "test-b", "test-c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("local ran %v, want %v\n%s", got, want, local.res.Stdout)
	}
	for _, name := range []string{"test-d", "test-e", "test-f"} {
		if local.status(name) != "hit" {
			t.Fatalf("local: %s is %s (%s)", name, local.status(name), local.why(name))
		}
	}
	for _, tk := range local.rep.Tasks {
		if tk.Status == "hit" && tk.Tier != "ci" {
			t.Fatalf("local reused %s from tier %q, want CI's record", tk.Name, tk.Tier)
		}
	}
	if _, j2 := iss.counts(); j2 == jwks {
		t.Fatalf("the laptop verified CI records without downloading the issuer's key set")
	}
	rows = append(rows, lcRow{label: "developer's machine (local)", stage: "local", where: "laptop: own dejamo home, signs with its own key", isolation: local.rep.Isolation,
		ran: local.with("passed"), reused: len(local.with("hit")), total: len(local.rep.Tasks), wall: local.elapsed,
		forced: forced(devDir, nil, []string{"run", "--store", "git:origin"})})
	// The laptop published its own records: same key and manifest as what
	// the pull request will produce, so the pull request finds them and
	// must refuse them.
	devPaths := map[string]string{}
	for _, tk := range local.rep.Tasks {
		if tk.Status == "passed" {
			devPaths[tk.Name] = tk.Record
		}
	}
	recs := w.records(t)
	for name, id := range devPaths {
		found := false
		for _, s := range recs {
			if s.rec.ID() == id {
				found = true
				if s.rec.Sig.Alg != "ed25519" {
					t.Fatalf("%s: the developer's record is signed %q", name, s.rec.Sig.Alg)
				}
			}
		}
		if !found {
			t.Fatalf("%s: the developer's record %s is not in origin's store", name, id)
		}
	}
	w.commitPush(t, devDir, "use common v2", "feature")

	// 3. Pull request job on the merge of feature into main. The laptop's
	// records are in the store but signed by a local key: the three edited
	// tasks run once more, now in CI.
	prDir := w.clone(t, "main")
	git(t, prDir, "merge", "-q", "--no-ff", "-m", "Merge feature into main", "origin/feature")
	pr := ciStage("pull request (pull_request)", "pr", prDir, []string{"test-a", "test-b", "test-c"})
	for _, tk := range pr.rep.Tasks {
		if tk.Status == "passed" && tk.Record != devPaths[tk.Name] {
			t.Fatalf("%s: the pull request produced record %s, the laptop %s: the test expected the same claim", tk.Name, tk.Record, devPaths[tk.Name])
		}
	}
	// The pull request's records are stored beside the laptop's: the same
	// claim under another signer's name. Neither replaced the other.
	recs = w.records(t)
	for name, id := range devPaths {
		by := map[string]int{}
		for _, s := range recs {
			if s.rec.ID() == id {
				by[s.rec.Sig.Alg]++
			}
		}
		if by["ed25519"] == 0 || by["github-oidc"] == 0 {
			t.Fatalf("after the pull request, the records for %s (%s) are signed %v: want the laptop's and CI's", name, id, by)
		}
	}

	// 4a. Merge queue on the merge result while main has not moved: the tree
	// is the one the pull request tested. Nothing runs.
	qDir := w.clone(t, "main")
	git(t, qDir, "merge", "-q", "--no-ff", "-m", "Merge pull request #1", "origin/feature")
	ciStage("merge queue, main unchanged (merge_group)", "queue", qDir, nil)

	// 4b. Main moved meanwhile: another change edited pkg/a/src.txt and
	// pkg/f/src.txt and landed before its own push job published anything.
	// The queue now tests a tree nobody tested: test-a reads the new shared
	// file and the new a, test-f the new f. Those two run; b and c reuse the
	// pull request's records, d and e main's.
	other := w.clone(t, "main")
	writeFile(t, other, "pkg/a/src.txt", "a ok v2\n")
	writeFile(t, other, "pkg/f/src.txt", "f ok v2\n")
	w.commitPush(t, other, "unrelated change", "main")
	q2Dir := w.clone(t, "main")
	git(t, q2Dir, "merge", "-q", "--no-ff", "-m", "Merge pull request #1", "origin/feature")
	q2 := ciStage("merge queue after main moved (merge_group)", "queue", q2Dir, []string{"test-a", "test-f"})
	for _, name := range []string{"test-b", "test-c"} {
		if q2.status(name) != "hit" {
			t.Fatalf("queue: %s is %s", name, q2.status(name))
		}
	}
	// The queue's commit becomes main.
	git(t, q2Dir, "push", "-q", "origin", "HEAD:main")

	// 5. Main's push job after the merge: everything was checked already.
	m2 := w.clone(t, "main")
	ciStage("main after the merge (push)", "main", m2, nil)

	// Totals over the change's life (everything after the first row).
	ran, every := 0, 0
	for _, r := range rows[1:] {
		ran += len(r.ran)
		every += r.total
	}
	t.Logf("executions after the change: %d with reuse, %d when every task runs at every stage", ran, every)
	if ran != 3+3+0+2+0 {
		t.Fatalf("executions over the change's life: %d", ran)
	}
	lcWriteReport(t, rows)
}

// lcWriteReport logs the measurements and, with -lifecycle-report, writes
// them as Markdown.
func lcWriteReport(t *testing.T, rows []lcRow) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "Platform: %s/%s. Variant: %s.\n\n", runtime.GOOS, runtime.GOARCH, lcVariant())
	fmt.Fprintf(&b, "| Stage | Where | Isolation | Ran (with dejamo) | Reused | Ran without reuse | Wall, with dejamo | Wall, --force |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|\n")
	withRuns, without := 0, 0
	var wallWith, wallWithout time.Duration
	for i, r := range rows {
		names := strings.Join(r.ran, ", ")
		if names == "" {
			names = "none"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %d (%s) | %d | %d | %d ms | %d ms |\n", r.label, r.where, r.isolation, len(r.ran), names, r.reused, r.total, r.wall.Milliseconds(), r.forced.Milliseconds())
		if i > 0 {
			withRuns += len(r.ran)
			without += r.total
			wallWith += r.wall
			wallWithout += r.forced
		}
	}
	fmt.Fprintf(&b, "| **The change's life (rows 2–6)** | | | **%d** | | **%d** | %d ms | %d ms |\n", withRuns, without, wallWith.Milliseconds(), wallWithout.Milliseconds())
	t.Log("\n" + b.String())
	if *lcReportPath != "" {
		if err := os.WriteFile(*lcReportPath, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
