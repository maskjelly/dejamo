//go:build e2e

package e2e

// Refusals: records that later stages must NOT reuse. Each test goes through
// the real binary, the git store in a bare repository and the OIDC stand-in
// over HTTP. A refusal is shown three ways: `dejamo plan` at pr, queue and main
// names the reason the stored record was rejected (so the record was found,
// and rejected for that reason, not merely missing), and a pull request job
// then runs the checks and passes.

import (
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

var lcRefusalTasks = map[string]string{"test-a": lcTasks["test-a"], "test-d": lcTasks["test-d"]}

var lcRefusalNames = []string{"test-a", "test-d"}

// lcRefusalWorld is a repository with two tasks whose main carries the
// standard policy, plus extra policy fields.
func lcRefusalWorld(t *testing.T, extra map[string]any) *lcWorld {
	t.Helper()
	iss := lcNewIssuer(t)
	p := lcPolicy(iss)
	for k, v := range extra {
		p[k] = v
	}
	return lcNewWorld(t, iss, lcRefusalTasks, lcFiles, p)
}

// produce runs main's push job on main with a token the job may alter.
func (w *lcWorld) produce(t *testing.T, j *lcJob, mod func(c map[string]any), extra ...string) {
	t.Helper()
	dir := w.clone(t, "main")
	if j == nil {
		j = &lcJob{}
	}
	j.claims = w.iss.trustedClaims("main", strings.TrimSpace(git(t, dir, "rev-parse", "HEAD")))
	if mod != nil {
		mod(j.claims)
	}
	o := w.ci(t, dir, "main", j, extra...)
	if got := o.with("passed"); o.res.Code != 0 || !reflect.DeepEqual(got, lcRefusalNames) {
		t.Fatalf("producing job: exit %d, passed %v\n%s", o.res.Code, got, o.res.Stderr)
	}
	for _, wn := range o.rep.Warnings {
		t.Fatalf("producing job warned: %s", wn)
	}
	n := 0
	for _, s := range w.records(t) {
		if s.rec.Sig != nil && s.rec.Sig.Alg == "github-oidc" {
			n++
		}
	}
	if n < len(lcRefusalNames) {
		t.Fatalf("producing job stored %d ID-token records", n)
	}
}

// expectPlans checks `dejamo plan` at each shared stage on dir's content;
// "{stage}" in whyContains stands for the stage.
func (w *lcWorld) expectPlans(t *testing.T, dir string, status string, whyContains ...string) {
	t.Helper()
	for _, stage := range []string{"pr", "queue", "main"} {
		o := w.plan(t, dir, stage)
		if o.res.Code != 0 {
			t.Fatalf("plan at %s: exit %d\n%s", stage, o.res.Code, o.res.Stderr)
		}
		for _, name := range lcRefusalNames {
			if got := o.status(name); got != status {
				t.Fatalf("plan at %s: %s is %q, want %q (why: %s)", stage, name, got, status, o.why(name))
			}
			for _, want := range whyContains {
				if want = strings.ReplaceAll(want, "{stage}", stage); !strings.Contains(o.why(name), want) {
					t.Fatalf("plan at %s: %s: why %q does not mention %q", stage, name, o.why(name), want)
				}
			}
		}
	}
}

// expectRefused checks that no shared stage reuses main's stored records
// and that a pull request job then runs every check and passes.
func (w *lcWorld) expectRefused(t *testing.T, why string) {
	t.Helper()
	dir := w.clone(t, "main")
	w.expectPlans(t, dir, "miss", "stored results are not trusted here: ", why)
	o := w.ci(t, dir, "pr", nil)
	if got := o.with("passed"); o.res.Code != 0 || !o.rep.OK || !reflect.DeepEqual(got, lcRefusalNames) {
		t.Fatalf("pull request job: exit %d, passed %v\n%s\n%s", o.res.Code, got, o.res.Stdout, o.res.Stderr)
	}
	t.Logf("refused at pr, queue and main: %s", o.why("test-a"))
}

// expectReused checks that every shared stage reuses main's records.
func (w *lcWorld) expectReused(t *testing.T) {
	t.Helper()
	w.expectPlans(t, w.clone(t, "main"), "hit")
}

// TestLifecycleRefusalControl: the fixture the refusals share does reuse a
// record from the trusted workflow, so each refusal below is caused by the
// one claim or byte it changes.
func TestLifecycleRefusalControl(t *testing.T) {
	w := lcRefusalWorld(t, nil)
	w.produce(t, nil, nil)
	w.expectReused(t)
}

func TestLifecycleRefusesLocalKey(t *testing.T) {
	// The policy on main names the developer's key, at tier dev.
	dev := newMachine(t)
	key := dev.dejamo(t, realDir(t), nil, "key")
	pub := ""
	for _, line := range strings.Split(key.Stdout, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "public" {
			pub = f[1]
		}
	}
	if pub == "" {
		t.Fatalf("dejamo key printed no public key:\n%s", key.Stdout)
	}
	w := lcRefusalWorld(t, map[string]any{"keys": []map[string]string{{"name": "dev laptop", "public": pub, "tier": "dev"}}})

	// The developer runs the checks and publishes the records to origin.
	devDir := w.clone(t, "main")
	o := lcDejamo(t, dev, devDir, nil, "run", "--store", "git:origin")
	if got := o.with("passed"); o.res.Code != 0 || !reflect.DeepEqual(got, lcRefusalNames) {
		t.Fatalf("developer run: exit %d, passed %v\n%s", o.res.Code, got, o.res.Stderr)
	}
	// A teammate's machine reuses them at the local stage: they are valid.
	mate := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "plan", "--store", "git:origin")
	for _, name := range lcRefusalNames {
		if mate.status(name) != "hit" {
			t.Fatalf("teammate's local plan: %s is %s (%s)", name, mate.status(name), mate.why(name))
		}
	}
	// No shared stage does.
	w.expectPlans(t, w.clone(t, "main"), "miss", "stage {stage} does not accept results from tier dev")
	t.Run("unlisted-key-beside-it", func(t *testing.T) {
		// Another developer, whose key no policy lists, publishes results
		// for the same files. They are stored beside the first developer's,
		// under names of their own, and replace nothing.
		before := len(w.records(t))
		o := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "run", "--force", "--store", "git:origin")
		if o.res.Code != 0 {
			t.Fatalf("second developer: exit %d\n%s", o.res.Code, o.res.Stderr)
		}
		if after := len(w.records(t)); after != before+len(lcRefusalNames) {
			t.Fatalf("the store held %d records, now %d: want %d more", before, after, len(lcRefusalNames))
		}
		// The teammate still reuses the listed developer's.
		mate := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "plan", "--store", "git:origin")
		for _, tk := range mate.rep.Tasks {
			if tk.Status != "hit" || tk.Tier != "dev" || tk.Signer != "dev laptop" {
				t.Fatalf("teammate's local plan: %s is %s, vouched by %q at tier %q (%s)", tk.Name, tk.Status, tk.Signer, tk.Tier, tk.Why)
			}
		}
		// And no shared stage takes either.
		w.expectRefused(t, "")
	})
	t.Run("unlisted-key", func(t *testing.T) {
		// Where no policy lists a developer's key, the results count on no
		// other machine and at no shared stage.
		w := lcRefusalWorld(t, nil)
		o := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "run", "--store", "git:origin")
		if got := o.with("passed"); o.res.Code != 0 || !reflect.DeepEqual(got, lcRefusalNames) {
			t.Fatalf("developer run: exit %d, passed %v\n%s", o.res.Code, got, o.res.Stderr)
		}
		mate := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "plan", "--store", "git:origin")
		for _, name := range lcRefusalNames {
			if mate.status(name) != "miss" || !strings.Contains(mate.why(name), "unknown key") {
				t.Fatalf("another machine's local plan: %s is %s (%s)", name, mate.status(name), mate.why(name))
			}
		}
		w.expectRefused(t, "unknown key")
	})
}

func TestLifecycleRefusesUntrustedWorkflow(t *testing.T) {
	for name, ref := range map[string]string{
		"other-workflow":          lcRepo + "/.github/workflows/other.yml@refs/heads/main",
		"workflow-from-pr-merge":  lcRepo + "/.github/workflows/dejamo.yml@refs/pull/1/merge",
		"workflow-from-branch":    lcRepo + "/.github/workflows/dejamo.yml@refs/heads/feature",
		"workflow-from-tag-main":  lcRepo + "/.github/workflows/dejamo.yml@refs/tags/main",
		"case-changed-repository": "ACME/widgets/.github/workflows/dejamo.yml@refs/heads/main",
	} {
		t.Run(name, func(t *testing.T) {
			w := lcRefusalWorld(t, nil)
			w.produce(t, nil, func(c map[string]any) { c["job_workflow_ref"] = ref })
			w.expectRefused(t, "is not trusted")
		})
	}
}

func TestLifecycleRefusesOtherRepository(t *testing.T) {
	t.Run("own-workflow", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, func(c map[string]any) {
			c["repository"] = "mallory/widgets"
			c["repository_id"] = "999"
			c["repository_owner"] = "mallory"
			c["job_workflow_ref"] = "mallory/widgets/.github/workflows/dejamo.yml@refs/heads/main"
		})
		w.expectRefused(t, `token repository "mallory/widgets" is not "acme/widgets"`)
	})
	t.Run("calls-the-trusted-reusable-workflow", func(t *testing.T) {
		// Anyone can call a public reusable workflow. The token then names
		// the trusted job_workflow_ref, and only repository tells it apart.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, func(c map[string]any) {
			c["repository"] = "mallory/widgets"
			c["repository_id"] = "999"
			c["repository_owner"] = "mallory"
			c["workflow_ref"] = "mallory/widgets/.github/workflows/ci.yml@refs/heads/main"
		})
		w.expectRefused(t, `token repository "mallory/widgets" is not "acme/widgets"`)
	})
}

func TestLifecycleRefusesSelfHostedRunner(t *testing.T) {
	w := lcRefusalWorld(t, nil)
	w.produce(t, nil, func(c map[string]any) { c["runner_environment"] = "self-hosted" })
	w.expectRefused(t, `runner environment "self-hosted" is not trusted`)
}

// Age is decided from the token's iat claim against the verifier's clock;
// exp is ignored on purpose (tokens expire minutes after they are issued).
// The policy's maxAgeDays, 30 by default, bounds it.
func TestLifecycleRefusesOldToken(t *testing.T) {
	day := int64(24 * time.Hour / time.Second)
	t.Run("two-days-old-is-reused", func(t *testing.T) {
		// Control: exp is long past, iat within 30 days.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, func(c map[string]any) { c["iat"] = time.Now().Unix() - 2*day })
		w.expectReused(t)
	})
	t.Run("thirty-one-days-old", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, func(c map[string]any) { c["iat"] = time.Now().Unix() - 31*day })
		w.expectRefused(t, "token is older than 30 days")
	})
	t.Run("policy-max-age", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		lcSetPolicy(t, w, func(p map[string]any) { p["github"].(map[string]any)["maxAgeDays"] = 1 })
		w.produce(t, nil, func(c map[string]any) { c["iat"] = time.Now().Unix() - 2*day })
		w.expectRefused(t, "token is older than 1 days")
	})
	t.Run("from-the-future", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, func(c map[string]any) { c["iat"] = time.Now().Unix() + 3600 })
		w.expectRefused(t, "token is from the future")
	})
}

// lcSetPolicy changes the trust section on main.
func lcSetPolicy(t *testing.T, w *lcWorld, edit func(p map[string]any)) {
	t.Helper()
	dir := w.clone(t, "main")
	data, err := os.ReadFile(dir + "/dejamo.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc["trust"].(map[string]any))
	b, _ := json.MarshalIndent(doc, "", "  ")
	writeFile(t, dir, "dejamo.json", string(b)+"\n")
	w.commitPush(t, dir, "change trust policy", "main")
}

func TestLifecycleRefusesAlteredRecord(t *testing.T) {
	t.Run("body-edited-same-id", func(t *testing.T) {
		// Fields outside the record id (result, executor, origin) are edited
		// in place: the file name still matches the content, only the
		// signature can tell.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, nil)
		n := w.rewriteRecords(t, func(s lcStored) (string, *record.Record) {
			s.rec.Result.DurationMs += 1
			s.rec.Origin.Run = "https://github.com/acme/widgets/actions/runs/1"
			return s.path, s.rec
		})
		if n != len(lcRefusalNames) {
			t.Fatalf("rewrote %d records", n)
		}
		w.expectRefused(t, "token was not issued for this record")
	})
	// forge drops the package files from every record's manifest, so that
	// the records match content that was never checked, and stores each
	// where at says.
	forge := func(t *testing.T, w *lcWorld, at func(s lcStored) string) {
		n := w.rewriteRecords(t, func(s lcStored) (string, *record.Record) {
			path := at(s)
			var keep [][3]string
			for _, f := range s.rec.Manifest.Files {
				if !strings.HasPrefix(f[0], "pkg/") {
					keep = append(keep, f)
				}
			}
			s.rec.Manifest.Files = keep
			s.rec.Manifest.Normalize()
			if path == "" {
				path = lcRecordPath(s.rec)
			}
			return path, s.rec
		})
		if n != len(lcRefusalNames) {
			t.Fatalf("rewrote %d records", n)
		}
		// The change under test edits both packages' files; only the forged
		// records would match it.
		dir := w.clone(t, "main")
		writeFile(t, dir, "pkg/a/src.txt", "a ok v9\n")
		writeFile(t, dir, "pkg/d/src.txt", "d ok v9\n")
		w.commitPush(t, dir, "edit a and d", "main")
	}
	t.Run("manifest-forged-new-name", func(t *testing.T) {
		// The attack that matters: the forged record is stored under the
		// name its new manifest gives, where a lookup for the edited files
		// finds it. Only the signature can tell.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, nil)
		forge(t, w, func(lcStored) string { return "" })
		w.expectRefused(t, "token was not issued for this record")
	})
	t.Run("manifest-forged-old-name", func(t *testing.T) {
		// Left under the name of the record it was made from, the forgery
		// is not where its own content says it belongs. Such an entry is
		// never read as a result, whoever signed it.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, nil)
		forge(t, w, func(s lcStored) string { return s.path })
		dir := w.clone(t, "main")
		w.expectPlans(t, dir, "miss")
		o := w.ci(t, dir, "pr", nil)
		if got := o.with("passed"); o.res.Code != 0 || !o.rep.OK || !reflect.DeepEqual(got, lcRefusalNames) {
			t.Fatalf("pull request job: exit %d, passed %v\n%s\n%s", o.res.Code, got, o.res.Stdout, o.res.Stderr)
		}
	})
	t.Run("isolation-upgraded", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("needs the default policy's ns requirement, which only Linux can meet")
		}
		// A trusted job that ran with --isolation view makes records the ci
		// tier refuses; editing executor.isolation to "ns" must not help.
		w := lcRefusalWorld(t, nil)
		w.produce(t, nil, nil, "--isolation", "view")
		w.expectPlans(t, w.clone(t, "main"), "miss", `tier ci needs isolation ns, record has "view"`)
		w.rewriteRecords(t, func(s lcStored) (string, *record.Record) {
			s.rec.Executor.Isolation = "ns"
			return s.path, s.rec
		})
		w.expectRefused(t, "token was not issued for this record")
	})
}

func TestLifecycleRefusesUnpublishedKey(t *testing.T) {
	t.Run("kid-not-in-key-set", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		w.produce(t, &lcJob{kid: "RETIRED-OR-UNKNOWN"}, nil)
		w.expectRefused(t, "not published by the issuer")
	})
	t.Run("published-kid-other-key", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		w.produce(t, &lcJob{key: lcNewIssuer(t).key}, nil)
		w.expectRefused(t, "token signature does not verify")
	})
	t.Run("token-from-another-issuer", func(t *testing.T) {
		// Another issuer, with its own valid key set, mints the token.
		w := lcRefusalWorld(t, nil)
		evil := lcNewIssuer(t)
		w.produce(t, &lcJob{key: evil.key, kid: evil.kid}, func(c map[string]any) { c["iss"] = evil.URL() })
		w.expectRefused(t, "token issuer")
	})
}

func TestLifecycleRefusesUnreachableIssuer(t *testing.T) {
	w := lcRefusalWorld(t, nil)
	w.produce(t, nil, nil)
	w.iss.stopIssuer()
	// Verification needs the key set; a shared stage keeps none on disk.
	w.expectRefused(t, "issuer key")
}

// The trust section comes from --policy-rev, so a pull request that edits it
// gains nothing. Each subtest also shows the control: the same plan with the
// pull request's own commit as --policy-rev would reuse the records, so the
// protection is real. And a shared stage that is not told where the policy
// comes from does not guess: it refuses to work.
func TestLifecycleRefusesSelfTrustingPullRequest(t *testing.T) {
	// prJob is the pull request's merge commit in a fresh clone.
	prDir := func(t *testing.T, w *lcWorld) string {
		dir := w.clone(t, "main")
		git(t, dir, "merge", "-q", "--no-ff", "-m", "Merge feature", "origin/feature")
		return dir
	}
	editTrust := func(t *testing.T, dir string, edit func(p map[string]any)) {
		data, err := os.ReadFile(dir + "/dejamo.json")
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		json.Unmarshal(data, &doc)
		edit(doc["trust"].(map[string]any))
		b, _ := json.MarshalIndent(doc, "", "  ")
		writeFile(t, dir, "dejamo.json", string(b)+"\n")
	}
	check := func(t *testing.T, w *lcWorld, why string) {
		dir := prDir(t, w)
		// Control: with the pull request's own policy the records count.
		own := lcDejamo(t, newMachine(t), dir, nil, "plan", "--stage", "pr", "--policy-rev", "HEAD", "--store", "git:origin")
		for _, name := range lcRefusalNames {
			if own.status(name) != "hit" {
				t.Fatalf("control (--policy-rev HEAD): %s is %s (%s)", name, own.status(name), own.why(name))
			}
		}
		for _, cmd := range []string{"plan", "run"} {
			none := newMachine(t).dejamo(t, dir, nil, cmd, "--stage", "pr", "--store", "git:origin")
			if none.Code != 2 || !strings.Contains(none.Stderr, "needs --policy-rev") {
				t.Fatalf("%s at a shared stage without --policy-rev: exit %d\n%s%s", cmd, none.Code, none.Stdout, none.Stderr)
			}
		}
		for _, stage := range []string{"pr", "queue", "main"} {
			o := w.plan(t, dir, stage)
			for _, name := range lcRefusalNames {
				if o.status(name) != "miss" || !strings.Contains(o.why(name), why) {
					t.Fatalf("with --policy-rev at %s: %s is %s (%s)", stage, name, o.status(name), o.why(name))
				}
			}
		}
		o := w.ci(t, dir, "pr", nil)
		if got := o.with("passed"); o.res.Code != 0 || !reflect.DeepEqual(got, lcRefusalNames) {
			t.Fatalf("pull request job: exit %d, passed %v\n%s", o.res.Code, got, o.res.Stderr)
		}
	}

	t.Run("adds-own-key-as-ci", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		dev := newMachine(t)
		dir := w.clone(t, "main")
		git(t, dir, "checkout", "-q", "-b", "feature")
		pub := ""
		for _, line := range strings.Split(dev.dejamo(t, dir, nil, "key").Stdout, "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "public" {
				pub = f[1]
			}
		}
		editTrust(t, dir, func(p map[string]any) {
			p["keys"] = []map[string]string{{"name": "me", "public": pub, "tier": "ci"}}
			p["isolation"] = map[string][]string{"ci": {"ns", "view", "seatbelt"}}
			p["deps"] = map[string][]string{"ci": {"setup", "host", "none"}}
		})
		o := lcDejamo(t, dev, dir, nil, "run", "--store", "git:origin")
		if o.res.Code != 0 {
			t.Fatalf("developer run: %s", o.res.Stderr)
		}
		w.commitPush(t, dir, "trust myself", "feature")
		check(t, w, "unknown key")
	})
	t.Run("adds-own-workflow-ref", func(t *testing.T) {
		w := lcRefusalWorld(t, nil)
		dir := w.clone(t, "main")
		git(t, dir, "checkout", "-q", "-b", "feature")
		prRef := lcRepo + "/.github/workflows/dejamo.yml@refs/pull/1/merge"
		editTrust(t, dir, func(p map[string]any) {
			gh := p["github"].(map[string]any)
			gh["workflows"] = []string{lcWorkflow, prRef}
			gh["runners"] = []string{"github-hosted", "self-hosted"}
		})
		w.commitPush(t, dir, "trust my workflow", "feature")
		// The pull request edits ci.yml to call dejamo.yml from its own ref;
		// that job signs records with a token naming that ref.
		job := prDir(t, w)
		claims := w.iss.trustedClaims("pr", strings.TrimSpace(git(t, job, "rev-parse", "HEAD")))
		claims["job_workflow_ref"] = prRef
		o := w.ci(t, job, "pr", &lcJob{claims: claims})
		if got := o.with("passed"); o.res.Code != 0 || !reflect.DeepEqual(got, lcRefusalNames) {
			t.Fatalf("pull request's own job: exit %d, passed %v\n%s", o.res.Code, got, o.res.Stderr)
		}
		check(t, w, "is not trusted")
	})
}

// A record's name carries its signer, so a record from a developer's machine
// for content CI already checked is stored beside CI's record. Before names
// did, it took the same place in the store, and the next shared stage ran
// the check again.
func TestLifecycleDevRecordDoesNotReplaceCIRecord(t *testing.T) {
	w := lcRefusalWorld(t, nil)
	w.produce(t, nil, nil)
	w.expectReused(t)
	before := w.records(t)
	// A developer forces a local run (or one whose laptop cannot verify the
	// CI records, e.g. because it cannot reach the issuer) and publishes.
	o := lcDejamo(t, newMachine(t), w.clone(t, "main"), nil, "run", "--force", "--store", "git:origin")
	if o.res.Code != 0 {
		t.Fatalf("developer run: %s", o.res.Stderr)
	}
	after := w.records(t)
	for _, s := range before {
		if alg := lcSigAlg(after, s.path); alg != "github-oidc" {
			t.Errorf("CI's record %s is now signed %q", s.path, alg)
		}
	}
	local := 0
	for _, s := range after {
		if s.rec.Sig != nil && s.rec.Sig.Alg == "ed25519" {
			local++
		}
	}
	if local != len(lcRefusalNames) || len(after) != len(before)+local {
		t.Errorf("the store holds %d records, %d of them the developer's; want %d and %d", len(after), local, len(before)+len(lcRefusalNames), len(lcRefusalNames))
	}
	w.expectReused(t)
}
