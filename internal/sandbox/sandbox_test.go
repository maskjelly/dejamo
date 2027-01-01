package sandbox

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary serve as the sandbox init: the namespace
// runner re-executes the current binary.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == helperArg {
		h, ok := testHelpers[os.Args[2]]
		if !ok {
			os.Stderr.WriteString("unknown helper " + os.Args[2] + "\n")
			os.Exit(2)
		}
		os.Exit(h(os.Args[3:]))
	}
	if IsInit(os.Args) {
		os.Exit(InitMain(os.Args))
	}
	os.Exit(m.Run())
}

// helperArg runs the test binary as one of testHelpers (registered by
// platform test files) instead of the tests: test.binary __helper name args.
const helperArg = "__helper"

var testHelpers = map[string]func(args []string) int{}

func viewSpec(t *testing.T, shell string) Spec {
	t.Helper()
	dir := t.TempDir()
	viewRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(viewRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Spec{
		Name:     "view-test",
		ViewRoot: viewRoot,
		RepoRoot: viewRoot,
		Shell:    shell,
		Env:      []string{"PATH=/usr/bin:/bin", "DEJAMO_A=1"},
		Tmp:      t.TempDir(),
		Timeout:  30 * time.Second,
	}
}

func runView(t *testing.T, s Spec) (string, Result) {
	t.Helper()
	var out bytes.Buffer
	s.Stdout, s.Stderr = &out, &out
	res, err := viewRunner{}.Run(context.Background(), s)
	if err != nil {
		t.Fatalf("%q: %v", s.Shell, err)
	}
	return out.String(), res
}

func TestViewExitCodes(t *testing.T) {
	for _, c := range []struct {
		shell string
		want  int
	}{{"exit 0", 0}, {"exit 7", 7}, {"kill -TERM $$", 143}, {"no-such-command-dejamo", 127}} {
		if _, res := runView(t, viewSpec(t, c.shell)); res.Exit != c.want || res.TimedOut {
			t.Errorf("%q: %+v, want exit %d", c.shell, res, c.want)
		}
	}
}

func TestViewTimeoutKillsGroup(t *testing.T) {
	s := viewSpec(t, `sh -c 'echo $$ > grandchild; exec sleep 30' & echo $! > child; sleep 30`)
	s.Timeout = time.Second
	start := time.Now()
	_, res := runView(t, s)
	if res.Exit != 124 || !res.TimedOut {
		t.Fatalf("%+v", res)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	for _, name := range []string{"child", "grandchild"} {
		b, err := os.ReadFile(filepath.Join(s.ViewRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("%s (pid %d) survived the timeout", name, pid)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func TestViewEnvAndCwd(t *testing.T) {
	t.Setenv("DEJAMO_TEST_CANARY", "leak")
	s := viewSpec(t, `pwd; env`)
	s.Cwd = "sub"
	out, res := runView(t, s)
	if res.Exit != 0 {
		t.Fatalf("%+v %s", res, out)
	}
	got := strings.Split(strings.TrimSpace(out), "\n")
	dir := filepath.Join(s.ViewRoot, "sub")
	if real, err := filepath.EvalSymlinks(dir); err == nil && got[0] != dir && got[0] != real {
		t.Fatalf("pwd %q, want %q", got[0], dir)
	}
	env := got[1:]
	env = withoutShellVars(env)
	want := append(append([]string{}, s.Env...), "PWD="+dir)
	sort.Strings(env)
	sort.Strings(want)
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("environment\n got %q\nwant %q", env, want)
	}
}

func TestSelect(t *testing.T) {
	r, err := Select("view")
	if err != nil || r.Name() != "view" || !r.MirrorsMounts() {
		t.Fatalf("view: %v %v", r, err)
	}
	r, err = Select("auto")
	if err != nil || (r.Name() != "view" && r.Name() != "ns") {
		t.Fatalf("auto: %v %v", r, err)
	}
	t.Logf("auto selects %q", r.Name())
	if _, err := Select("bogus"); err == nil {
		t.Fatal("bogus mode accepted")
	}
}

// withoutShellVars drops the variables a shell sets by itself (bash, which
// is /bin/sh on macOS, exports SHLVL and _).
func withoutShellVars(env []string) []string {
	var out []string
	for _, e := range env {
		if !strings.HasPrefix(e, "SHLVL=") && !strings.HasPrefix(e, "_=") {
			out = append(out, e)
		}
	}
	return out
}
