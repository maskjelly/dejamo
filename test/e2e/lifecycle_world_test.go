//go:build e2e

package e2e

// The world the lifecycle tests run in: one bare repository that stands for
// GitHub, the OIDC stand-in, and helpers that play a developer's laptop and
// CI jobs. Every CI job starts from a fresh clone and an empty dejamo home.

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

var lcReportPath = flag.String("lifecycle-report", "", "write the lifecycle walk-through's measurements as Markdown to this file")

// lcIsolation is the isolation CI jobs run with: Linux namespaces where they
// exist. Elsewhere (macOS) only "view" is available, and the policy has to
// admit it for the ci tier; see lcPolicy.
func lcIsolation() string {
	if runtime.GOOS == "linux" {
		return "ns"
	}
	return "view"
}

// lcVariant names, for logs and results, which trust rules a run exercised.
func lcVariant() string {
	if runtime.GOOS == "linux" {
		return "linux: CI jobs use --isolation ns; default policy (ci tier needs ns)"
	}
	return runtime.GOOS + `: CI jobs use --isolation view; policy overrides "isolation": {"ci": ["view"]}`
}

// lcTasks: six small packages with one test each. Tasks a, b and c also read
// shared/common.txt. README.md is read by nobody.
var lcTasks = map[string]string{
	"test-a": "cat pkg/a/src.txt shared/common.txt > /dev/null && grep -q ok pkg/a/src.txt",
	"test-b": "cat pkg/b/src.txt shared/common.txt > /dev/null && grep -q ok pkg/b/src.txt",
	"test-c": "cat pkg/c/src.txt shared/common.txt > /dev/null && grep -q ok pkg/c/src.txt",
	"test-d": "grep -q ok pkg/d/src.txt",
	"test-e": "grep -q ok pkg/e/src.txt",
	"test-f": "grep -q ok pkg/f/src.txt",
}

var lcFiles = map[string]string{
	"README.md":          "widgets\n",
	"shared/common.txt":  "common v1\n",
	"pkg/a/src.txt":      "a ok v1\n",
	"pkg/b/src.txt":      "b ok v1\n",
	"pkg/c/src.txt":      "c ok v1\n",
	"pkg/d/src.txt":      "d ok v1\n",
	"pkg/e/src.txt":      "e ok v1\n",
	"pkg/f/src.txt":      "f ok v1\n",
	"pkg/a/notes.txt":    "not read by anything\n",
	"shared/unused.conf": "not read by anything\n",
}

// lcPolicy is the trust section main carries.
func lcPolicy(iss *lcIssuer) map[string]any {
	p := map[string]any{
		"github": map[string]any{
			"issuer":     iss.URL(),
			"repository": lcRepo,
			"workflows":  []string{lcWorkflow},
		},
	}
	if runtime.GOOS != "linux" {
		p["isolation"] = map[string][]string{"ci": {"view"}}
	}
	return p
}

// lcConfig renders dejamo.json.
func lcConfig(t *testing.T, tasks map[string]string, policy map[string]any) string {
	t.Helper()
	doc := map[string]any{"tasks": tasks}
	if policy != nil {
		doc["trust"] = policy
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

type lcWorld struct {
	origin string // bare repository: "GitHub"
	iss    *lcIssuer
}

// lcNewWorld creates origin with one commit on main holding files and a
// dejamo.json with tasks and policy.
func lcNewWorld(t *testing.T, iss *lcIssuer, tasks map[string]string, files map[string]string, policy map[string]any) *lcWorld {
	t.Helper()
	w := &lcWorld{origin: filepath.Join(realDir(t), "origin.git"), iss: iss}
	git(t, filepath.Dir(w.origin), "init", "-q", "--bare", "-b", "main", w.origin)
	seed := w.clone(t, "main")
	for p, c := range files {
		writeFile(t, seed, p, c)
	}
	writeFile(t, seed, "dejamo.json", lcConfig(t, tasks, policy))
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "initial")
	git(t, seed, "push", "-q", "origin", "HEAD:main")
	return w
}

// clone makes a fresh clone of origin with ref checked out (a branch name);
// an empty origin gives an empty clone.
func (w *lcWorld) clone(t *testing.T, ref string) string {
	t.Helper()
	dir := filepath.Join(realDir(t), "repo")
	git(t, filepath.Dir(dir), "clone", "-q", w.origin, dir)
	if ref != "" && strings.TrimSpace(git(t, dir, "branch", "-r", "--list", "origin/"+ref)) != "" {
		git(t, dir, "checkout", "-q", "-B", ref, "origin/"+ref)
	}
	return dir
}

// commit commits everything in dir and pushes it to origin's branch.
func (w *lcWorld) commitPush(t *testing.T, dir, msg, branch string) string {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", msg)
	git(t, dir, "push", "-q", "origin", "HEAD:"+branch)
	return strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
}

// lcReport is the part of dejamo's JSON report the tests read.
type lcReport struct {
	OK        bool           `json:"ok"`
	Stage     string         `json:"stage"`
	Isolation string         `json:"isolation"`
	Tracker   string         `json:"tracker"`
	WallMs    int64          `json:"wallMs"`
	Counts    map[string]int `json:"counts"`
	Warnings  []string       `json:"warnings"`
	Tasks     []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Why    string `json:"why"`
		Signer string `json:"signer"`
		Tier   string `json:"tier"`
		Record string `json:"record"`
		Error  string `json:"error"`
	} `json:"tasks"`
}

// lcOutcome is one invocation of dejamo as seen from outside.
type lcOutcome struct {
	res     result
	rep     lcReport
	elapsed time.Duration
}

func (o lcOutcome) status(task string) string {
	for _, tk := range o.rep.Tasks {
		if tk.Name == task {
			return tk.Status
		}
	}
	return ""
}

// with returns the names of the tasks with status, sorted.
func (o lcOutcome) with(status string) []string {
	var out []string
	for _, tk := range o.rep.Tasks {
		if tk.Status == status {
			out = append(out, tk.Name)
		}
	}
	sort.Strings(out)
	return out
}

func (o lcOutcome) why(task string) string {
	for _, tk := range o.rep.Tasks {
		if tk.Name == task {
			return tk.Why
		}
	}
	return ""
}

// lcDejamo runs dejamo with --json and parses its report.
func lcDejamo(t *testing.T, m *machine, dir string, env []string, args ...string) lcOutcome {
	t.Helper()
	start := time.Now()
	res := m.dejamo(t, dir, env, append(args, "--json")...)
	o := lcOutcome{res: res, elapsed: time.Since(start)}
	if err := json.Unmarshal([]byte(res.Stdout), &o.rep); err != nil {
		t.Fatalf("dejamo %s: exit %d, no JSON report (%v)\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.Code, err, res.Stdout, res.Stderr)
	}
	return o
}

// ciArgs are the flags the workflow passes: policy from main, records in
// origin's git store.
func lcCIArgs(cmd string) []string {
	args := []string{cmd, "--policy-rev", "origin/main", "--store", "git:origin"}
	if cmd == "run" {
		args = append(args, "--isolation", lcIsolation())
	}
	return args
}

// ci runs one CI job of stage in dir (already a fresh clone with the content
// checked out) on a fresh machine. mod may change the job's token; the stage
// comes from GITHUB_EVENT_NAME, as in a workflow.
func (w *lcWorld) ci(t *testing.T, dir, stage string, j *lcJob, extra ...string) lcOutcome {
	t.Helper()
	sha := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	if j == nil {
		j = &lcJob{}
	}
	if j.claims == nil {
		j.claims = w.iss.trustedClaims(stage, sha)
	}
	out := lcDejamo(t, newMachine(t), dir, w.iss.job(t, j), append(lcCIArgs("run"), extra...)...)
	if out.rep.Stage != stage {
		t.Fatalf("job for %s ran at stage %q", stage, out.rep.Stage)
	}
	return out
}

// plan asks, on a fresh machine with policy from main, what stage would do.
func (w *lcWorld) plan(t *testing.T, dir, stage string) lcOutcome {
	t.Helper()
	return lcDejamo(t, newMachine(t), dir, nil, append(lcCIArgs("plan"), "--stage", stage)...)
}

// lcStored is one record in origin's git store.
type lcStored struct {
	path string
	rec  *record.Record
}

// records lists the records under refs/dejamo/records in origin.
func (w *lcWorld) records(t *testing.T) []lcStored {
	t.Helper()
	tip := strings.TrimSpace(lcGitRun(t, w.origin, nil, nil, "rev-parse", "--verify", "--quiet", "refs/dejamo/records"))
	if tip == "" {
		return nil
	}
	var out []lcStored
	for _, p := range strings.Fields(lcGitRun(t, w.origin, nil, nil, "ls-tree", "-r", "--name-only", tip)) {
		rec, err := record.Decode([]byte(lcGitRun(t, w.origin, nil, nil, "cat-file", "blob", tip+":"+p)))
		if err != nil {
			t.Fatalf("record %s: %v", p, err)
		}
		out = append(out, lcStored{p, rec})
	}
	return out
}

// rewriteRecords replaces records in origin's store, as anyone with push
// access to refs/dejamo/records could: edit returns the new path and record,
// or "" to leave the record alone.
func (w *lcWorld) rewriteRecords(t *testing.T, edit func(s lcStored) (string, *record.Record)) int {
	t.Helper()
	old := strings.TrimSpace(lcGitRun(t, w.origin, nil, nil, "rev-parse", "refs/dejamo/records"))
	idx := []string{"GIT_INDEX_FILE=" + filepath.Join(realDir(t), "index")}
	lcGitRun(t, w.origin, idx, nil, "read-tree", old)
	n := 0
	for _, s := range w.records(t) {
		newPath, rec := edit(s)
		if newPath == "" {
			continue
		}
		blob := strings.TrimSpace(lcGitRun(t, w.origin, nil, rec.Encode(), "hash-object", "-w", "--stdin"))
		info := ""
		if newPath != s.path {
			info = "0 0000000000000000000000000000000000000000\t" + s.path + "\n"
		}
		info += "100644 " + blob + "\t" + newPath + "\n"
		lcGitRun(t, w.origin, idx, []byte(info), "update-index", "--add", "--index-info")
		n++
	}
	tree := strings.TrimSpace(lcGitRun(t, w.origin, idx, nil, "write-tree"))
	commit := strings.TrimSpace(lcGitRun(t, w.origin, nil, nil, "-c", "user.name=mallory", "-c", "user.email=m@example.invalid", "commit-tree", tree, "-m", "dejamo records"))
	lcGitRun(t, w.origin, nil, nil, "update-ref", "refs/dejamo/records", commit, old)
	return n
}

// lcRecordPath is the store layout (internal/store:
// r/<k2>/<key>/<name>.json).
func lcRecordPath(rec *record.Record) string {
	return "r/" + rec.L1[:2] + "/" + rec.L1 + "/" + rec.Name() + ".json"
}

// lcGitRun runs git with extra environment and input; --quiet failures of
// rev-parse return "".
func lcGitRun(t *testing.T, dir string, env []string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if len(args) > 0 && args[0] == "rev-parse" && strings.Contains(strings.Join(args, " "), "--quiet") {
			return ""
		}
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return out.String()
}

// lcSigAlg returns the signature algorithm of the stored record at path.
func lcSigAlg(recs []lcStored, path string) string {
	for _, s := range recs {
		if s.path == path && s.rec.Sig != nil {
			return s.rec.Sig.Alg
		}
	}
	return ""
}
