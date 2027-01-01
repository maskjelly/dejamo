package engine_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/engine"
	"github.com/maskjelly/dejamo/internal/record"
	"github.com/maskjelly/dejamo/internal/trust"
)

// isolate cuts the test off from the developer's git configuration, dejamo
// state, signing key and CI environment. It returns the key file path.
func isolate(t *testing.T) string {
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
	key := filepath.Join(t.TempDir(), "key.json")
	t.Setenv("DEJAMO_KEY_FILE", key)
	for _, n := range []string{"GITHUB_EVENT_NAME", "GITHUB_ACTIONS", "ACTIONS_ID_TOKEN_REQUEST_URL",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN", "DEJAMO_STAGE", "GITHUB_SHA", "GITHUB_RUN_ID"} {
		t.Setenv(n, "")
	}
	return key
}

func tempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func commit(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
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

func remove(t *testing.T, root, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}

// config renders a dejamo.json.
func cfgJSON(t *testing.T, tasks map[string]any, extra map[string]any) string {
	t.Helper()
	doc := map[string]any{"tasks": tasks}
	for k, v := range extra {
		doc[k] = v
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newRepo creates and commits a repository holding files.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := tempDir(t)
	git(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		write(t, dir, p, c)
	}
	commit(t, dir)
	return dir
}

func run(t *testing.T, o engine.Options) *engine.Report {
	t.Helper()
	if o.Jobs == 0 {
		o.Jobs = 4
	}
	rep, err := engine.Run(context.Background(), o)
	if err != nil {
		t.Fatalf("engine.Run: %v", err)
	}
	return rep
}

// shared runs at a shared stage. Such a stage takes its trust policy from a
// commit, never from the work tree, so the work tree is committed first and
// the policy the test wrote is the one that applies.
func shared(t *testing.T, o engine.Options) *engine.Report {
	t.Helper()
	commit(t, o.Root)
	o.PolicyRev = "HEAD"
	return run(t, o)
}

func outcomes(rep *engine.Report) map[string]*engine.Outcome {
	m := map[string]*engine.Outcome{}
	for _, o := range rep.Outcomes {
		m[o.Name] = o
	}
	return m
}

func describe(rep *engine.Report) string {
	var b strings.Builder
	for _, o := range rep.Outcomes {
		b.WriteString("  " + o.Name + ": " + o.Status)
		if o.Why != "" {
			b.WriteString(" (" + o.Why + ")")
		}
		if o.Err != nil {
			b.WriteString(" err=" + o.Err.Error())
		}
		b.WriteString("\n")
	}
	if len(rep.Warnings) > 0 {
		b.WriteString("  warnings: " + strings.Join(rep.Warnings, " | ") + "\n")
	}
	return b.String()
}

func wantStatus(t *testing.T, rep *engine.Report, name, status string) *engine.Outcome {
	t.Helper()
	o := outcomes(rep)[name]
	if o == nil {
		t.Fatalf("no outcome for %s; have:\n%s", name, describe(rep))
	}
	if o.Status != status {
		t.Errorf("%s: status %q, want %q\n%s", name, o.Status, status, describe(rep))
	}
	return o
}

func wantAll(t *testing.T, rep *engine.Report, status string) {
	t.Helper()
	for _, o := range rep.Outcomes {
		if o.Status != status {
			t.Errorf("%s: status %q, want %q\n%s", o.Name, o.Status, status, describe(rep))
			return
		}
	}
}

func readLog(t *testing.T, o *engine.Outcome) string {
	t.Helper()
	if o.LogPath == "" {
		t.Fatalf("%s has no log", o.Name)
	}
	b, err := os.ReadFile(o.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func recordFiles(t *testing.T, repo string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repo, ".git", "dejamo", "store", "r", "*", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

// ---- GitHub ID tokens, minted offline ----

const (
	ghRepo = "owner/name"
	ghWF   = "owner/name/.github/workflows/dejamo.yml@refs/heads/main"
	ghKid  = "testkid"
)

var (
	rsaOnce sync.Once
	rsaKey  *rsa.PrivateKey
)

func testRSA() *rsa.PrivateKey {
	rsaOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		rsaKey = k
	})
	return rsaKey
}

func jwks() trust.StaticJWKS { return trust.StaticJWKS{ghKid: &testRSA().PublicKey} }

// ghSigner mints GitHub Actions-like ID tokens whose audience is the body
// digest, as the real token service does.
type ghSigner struct {
	workflow string
	runner   string
}

func (s *ghSigner) Describe() string { return "test GitHub signer" }

func (s *ghSigner) Sign(bodyDigest string) (*record.Sig, error) {
	wf := s.workflow
	if wf == "" {
		wf = ghWF
	}
	runner := s.runner
	if runner == "" {
		runner = "github-hosted"
	}
	now := time.Now()
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": ghKid}
	claims := map[string]any{
		"iss":                trust.DefaultGitHubIssuer,
		"aud":                trust.Audience(bodyDigest),
		"iat":                now.Unix(),
		"nbf":                now.Unix(),
		"exp":                now.Add(10 * time.Minute).Unix(),
		"repository":         ghRepo,
		"ref":                "refs/heads/main",
		"event_name":         "push",
		"workflow_ref":       wf,
		"job_workflow_ref":   wf,
		"run_id":             "777",
		"run_attempt":        "1",
		"runner_environment": runner,
	}
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	in := enc(header) + "." + enc(claims)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, testRSA(), crypto.SHA256, sum[:])
	if err != nil {
		return nil, err
	}
	return &record.Sig{Alg: "github-oidc", JWT: in + "." + base64.RawURLEncoding.EncodeToString(sig)}, nil
}

func ghRule() map[string]any {
	return map[string]any{"repository": ghRepo, "workflows": []string{ghWF}, "runners": []string{"github-hosted"}}
}

func decodeRecord(t *testing.T, b []byte) *record.Record {
	t.Helper()
	r, err := record.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
