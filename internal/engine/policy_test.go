package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/engine"
	"github.com/maskjelly/dejamo/internal/trust"
)

// warned reports whether some warning of rep contains sub.
func warned(rep *engine.Report, sub string) bool {
	for _, w := range rep.Warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// otherKey creates a second signing key and returns its file and the key.
func otherKey(t *testing.T) (string, *trust.Key) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "other.json")
	k, err := trust.LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, k
}

// runAs runs with the signing key in keyFile and switches back to back.
func runAs(t *testing.T, keyFile, back string, o engine.Options) *engine.Report {
	t.Helper()
	t.Setenv("DEJAMO_KEY_FILE", keyFile)
	defer os.Setenv("DEJAMO_KEY_FILE", back)
	return run(t, o)
}

func trustKey(k *trust.Key) map[string]any {
	return map[string]any{"trust": map[string]any{"keys": []any{map[string]any{"name": "b", "public": k.PublicString(), "tier": "dev"}}}}
}

const policyDiffers = "trust section of this work tree differs"

func TestSharedStageWithoutPolicyRevRunsNothing(t *testing.T) {
	isolate(t)
	marker := filepath.Join(tempDir(t), "ran")
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "touch " + marker + " && cat src/a.txt"}, nil),
	})
	for _, stage := range []string{"pr", "queue", "main"} {
		for _, o := range []engine.Options{
			{Root: repo, Stage: stage},
			{Root: repo, Stage: stage, PlanOnly: true},
			{Root: repo, Stage: stage, EnvOnly: true},
		} {
			rep, err := engine.Run(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), "--policy-rev") {
				t.Errorf("stage %s planOnly=%v envOnly=%v: err = %v, report %v; want an error naming --policy-rev", stage, o.PlanOnly, o.EnvOnly, err, rep)
			}
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("a task ran without a policy (marker: %v)", err)
	}
}

func TestPolicyRevThatDoesNotResolveIsAnError(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, map[string]any{"t": "cat src/a.txt"}, nil),
	})
	for _, rev := range []string{"no-such-branch", "deadbeef", "--help"} {
		for _, stage := range []string{"local", "pr"} {
			_, err := engine.Run(context.Background(), engine.Options{Root: repo, Stage: stage, PlanOnly: true, PolicyRev: rev})
			if err == nil || !strings.Contains(err.Error(), rev) {
				t.Errorf("stage %s, PolicyRev %q: err = %v, want one naming it", stage, rev, err)
			}
		}
	}
	_, err := engine.Run(context.Background(), engine.Options{Root: repo, Stage: "pr", PlanOnly: true, PolicyRev: ""})
	if err == nil || !strings.Contains(err.Error(), "--policy-rev") {
		t.Errorf("empty PolicyRev at pr: err = %v, want one naming --policy-rev", err)
	}
}

func TestPolicyRevWithoutConfigAppliesTheDefaultPolicy(t *testing.T) {
	keyA := isolate(t)
	keyB, kb := otherKey(t)
	repo := newRepo(t, map[string]string{"src/a.txt": "a\n"})
	bare := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	tasks := map[string]any{"t": "cat src/a.txt"}
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, trustKey(kb)))
	commit(t, repo)
	runAs(t, keyB, keyA, engine.Options{Root: repo})

	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit) // the work tree trusts B
	rep = run(t, engine.Options{Root: repo, PlanOnly: true, PolicyRev: bare})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "unknown key") {
		t.Errorf("Why = %q, want unknown key", o.Why)
	}
	if rep.Policy != bare {
		t.Errorf("Policy = %q, want %s", rep.Policy, bare)
	}
}

func TestPolicyRevAcceptsTagsShortIdsAndAncestors(t *testing.T) {
	isolate(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, nil),
	})
	first := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	git(t, repo, "tag", "light")
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "tag", "-a", "-m", "x", "annotated")
	write(t, repo, "src/a.txt", "a2\n")
	commit(t, repo)
	for _, rev := range []string{"light", "annotated", first[:10], "HEAD~1"} {
		for _, stage := range []string{"local", "pr"} {
			rep := run(t, engine.Options{Root: repo, Stage: stage, PlanOnly: true, PolicyRev: rev})
			if rep.Policy != first {
				t.Errorf("stage %s, PolicyRev %q: Policy = %q, want %s", stage, rev, rep.Policy, first)
			}
		}
	}
}

// cloneWithOrigin makes a bare repository holding files, pushed from a
// seed repository, and returns a clone of it, which has origin/HEAD.
func cloneWithOrigin(t *testing.T, files map[string]string) string {
	t.Helper()
	base := tempDir(t)
	origin := filepath.Join(base, "origin.git")
	git(t, base, "init", "-q", "--bare", "-b", "main", origin)
	seed := newRepo(t, files)
	git(t, seed, "push", "-q", origin, "main")
	git(t, base, "clone", "-q", origin, "work")
	work := filepath.Join(base, "work")
	git(t, work, "rev-parse", "--verify", "refs/remotes/origin/HEAD")
	return work
}

func TestLocalPolicyComesFromOriginHEAD(t *testing.T) {
	keyA := isolate(t)
	keyB, kb := otherKey(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	work := cloneWithOrigin(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, nil),
	})
	runAs(t, keyB, keyA, engine.Options{Root: work})

	// (c) The work tree's policy is the one of origin/HEAD.
	rep := run(t, engine.Options{Root: work, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "unknown key") {
		t.Errorf("Why = %q, want unknown key", o.Why)
	}
	if rep.Policy != "origin/HEAD" {
		t.Errorf("Policy = %q, want origin/HEAD", rep.Policy)
	}
	if warned(rep, policyDiffers) {
		t.Errorf("identical policy warned: %q", rep.Warnings)
	}

	// (a) The work tree trusts B: not here.
	write(t, work, "dejamo.json", cfgJSON(t, tasks, trustKey(kb)))
	rep = run(t, engine.Options{Root: work, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)
	if rep.Policy != "origin/HEAD" {
		t.Errorf("Policy = %q, want origin/HEAD", rep.Policy)
	}
	if !warned(rep, policyDiffers) {
		t.Errorf("warnings %q do not say the work tree's trust section differs", rep.Warnings)
	}

	// (b) Committed and named, it applies.
	commit(t, work)
	rep = run(t, engine.Options{Root: work, PlanOnly: true, PolicyRev: "HEAD"})
	o = wantStatus(t, rep, "t", engine.StatusHit)
	if o.Tier != "dev" {
		t.Errorf("Tier = %q, want dev", o.Tier)
	}
	if head := strings.TrimSpace(git(t, work, "rev-parse", "HEAD")); rep.Policy != head {
		t.Errorf("Policy = %q, want %s", rep.Policy, head)
	}
	// Committed but not pushed: origin/HEAD still decides.
	rep = run(t, engine.Options{Root: work, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusMiss)

	// Pushed and fetched: origin/HEAD now trusts B, without a warning.
	git(t, work, "push", "-q", "origin", "HEAD:main")
	git(t, work, "fetch", "-q")
	rep = run(t, engine.Options{Root: work, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)
	if warned(rep, policyDiffers) {
		t.Errorf("identical policy warned: %q", rep.Warnings)
	}
}

func TestLocalPolicyFromWorkTreeWhenOriginHasNoConfig(t *testing.T) {
	keyA := isolate(t)
	keyB, kb := otherKey(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	work := cloneWithOrigin(t, map[string]string{"src/a.txt": "a\n"})
	write(t, work, "dejamo.json", cfgJSON(t, tasks, trustKey(kb)))
	runAs(t, keyB, keyA, engine.Options{Root: work})

	rep := run(t, engine.Options{Root: work, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusHit)
	if o.Tier != "dev" {
		t.Errorf("Tier = %q, want dev", o.Tier)
	}
	if rep.Policy != "" {
		t.Errorf("Policy = %q, want empty (the work tree's)", rep.Policy)
	}
	if warned(rep, policyDiffers) {
		t.Errorf("warned although origin has no policy: %q", rep.Warnings)
	}
}

func TestLocalPolicyFromWorkTreeWithoutRemote(t *testing.T) {
	keyA := isolate(t)
	keyB, kb := otherKey(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	repo := newRepo(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, nil),
	})
	runAs(t, keyB, keyA, engine.Options{Root: repo})
	write(t, repo, "dejamo.json", cfgJSON(t, tasks, trustKey(kb)))
	rep := run(t, engine.Options{Root: repo, PlanOnly: true})
	wantStatus(t, rep, "t", engine.StatusHit)
	if rep.Policy != "" || warned(rep, policyDiffers) {
		t.Errorf("Policy = %q, warnings %q; want the work tree's policy, no warning", rep.Policy, rep.Warnings)
	}
}

func TestLocalStageAllowsNewEnvironmentVariablesOverOriginHEAD(t *testing.T) {
	isolate(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	work := cloneWithOrigin(t, map[string]string{
		"src/a.txt":   "a\n",
		"dejamo.json": cfgJSON(t, tasks, map[string]any{"env": []string{"OLDVAR"}}),
	})
	write(t, work, "dejamo.json", cfgJSON(t, tasks, map[string]any{"env": []string{"OLDVAR", "NEWVAR"}}))
	rep, err := engine.Run(context.Background(), engine.Options{Root: work, PlanOnly: true})
	if err != nil {
		t.Fatalf("err = %v, want none at stage local", err)
	}
	if rep.Policy != "origin/HEAD" {
		t.Errorf("Policy = %q, want origin/HEAD", rep.Policy)
	}
}

// A configuration on the default branch that cannot be read must not hand
// the decision to the checked-out branch: nothing made elsewhere counts
// until it is repaired, and the run says so.
func TestLocalPolicyIsEmptyWhenOriginHEADConfigIsBroken(t *testing.T) {
	keyA := isolate(t)
	keyB, kb := otherKey(t)
	tasks := map[string]any{"t": "cat src/a.txt"}
	work := cloneWithOrigin(t, map[string]string{"src/a.txt": "a\n", "dejamo.json": "{ this is not JSON\n"})
	write(t, work, "dejamo.json", cfgJSON(t, tasks, trustKey(kb)))
	runAs(t, keyB, keyA, engine.Options{Root: work})

	rep := run(t, engine.Options{Root: work, PlanOnly: true})
	o := wantStatus(t, rep, "t", engine.StatusMiss)
	if !strings.Contains(o.Why, "not trusted here") {
		t.Errorf("Why = %q, want the stored result refused", o.Why)
	}
	if rep.Policy != "origin/HEAD" {
		t.Errorf("Policy = %q, want origin/HEAD", rep.Policy)
	}
	if !warned(rep, "cannot be used") {
		t.Errorf("no warning about the broken configuration: %q", rep.Warnings)
	}
	// The machine's own results still count.
	run(t, engine.Options{Root: work})
	wantStatus(t, run(t, engine.Options{Root: work, PlanOnly: true}), "t", engine.StatusHit)
}
