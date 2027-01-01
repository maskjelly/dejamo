//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/view"

	"golang.org/x/sys/unix"
)

// nsOrSkip returns the namespace runner, or skips the test when this
// machine has no namespaces. DEJAMO_REQUIRE_NS=1 turns the skip into a
// failure, so that a run that is meant to exercise the sandbox cannot pass
// by skipping.
func nsOrSkip(t *testing.T) Runner {
	t.Helper()
	r, err := newNamespaceRunner()
	if err != nil {
		if !errors.Is(err, ErrNoNamespaces) {
			t.Fatalf("error does not wrap ErrNoNamespaces: %v", err)
		}
		if os.Getenv("DEJAMO_REQUIRE_NS") == "1" {
			t.Fatalf("namespaces required: %v", err)
		}
		t.Skip(err)
	}
	if r.Name() != "ns" || r.MirrorsMounts() {
		t.Fatalf("runner %q mirrors=%v", r.Name(), r.MirrorsMounts())
	}
	return r
}

// TestNamespaceAvailability reports what newNamespaceRunner says. With
// DEJAMO_EXPECT_NO_NS=1 it checks the refusal and its hint instead.
func TestNamespaceAvailability(t *testing.T) {
	_, err := newNamespaceRunner()
	t.Logf("newNamespaceRunner: %v", err)
	if os.Getenv("DEJAMO_EXPECT_NO_NS") == "1" {
		if !errors.Is(err, ErrNoNamespaces) {
			t.Fatalf("want ErrNoNamespaces, got %v", err)
		}
		if !strings.Contains(err.Error(), "sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0") {
			t.Fatalf("hint missing: %v", err)
		}
	}
}

// task is one materialized task directory, laid out as the engine does.
type task struct {
	repo string // the real repository
	dir  string // the task directory
	view *view.View
	home string
	tmp  string
}

// newTask creates a git repository holding files (a value starting with
// "->" makes a symlink), snapshots it, and materializes scope.
func newTask(t *testing.T, files map[string]string, scope []string, mountNames ...string) *task {
	t.Helper()
	base := t.TempDir()
	return newTaskAt(t, base, base, files, scope, mountNames...)
}

// newTaskAt is newTask with the repository in repoBase and the task
// directory (view, home, tmp) and snapshot in base.
func newTaskAt(t *testing.T, repoBase, base string, files map[string]string, scope []string, mountNames ...string) *task {
	t.Helper()
	repo := filepath.Join(repoBase, "repo")
	for name, content := range files {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(content, "->"); ok {
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, repo, "init", "-q")
	skip := func(p string) bool {
		for _, part := range strings.Split(p, "/") {
			for _, m := range mountNames {
				if part == m {
					return true
				}
			}
		}
		return false
	}
	snap, err := snapshot.FromWorktree(repo, filepath.Join(base, "snap"), skip)
	if err != nil {
		t.Fatal(err)
	}
	set, err := glob.Compile(scope)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "task")
	tk := &task{repo: repo, dir: dir, home: filepath.Join(dir, "home"), tmp: filepath.Join(dir, "tmp")}
	for _, d := range []string{tk.home, tk.tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if tk.view, err = view.Materialize(snap.Scope(set), filepath.Join(dir, filepath.Base(repo))); err != nil {
		t.Fatal(err)
	}
	return tk
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (tk *task) spec(shell string) Spec {
	return Spec{
		Name:     "test",
		ViewRoot: tk.view.Dir,
		RepoRoot: tk.repo,
		Shell:    shell,
		Env:      []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + tk.home, "TMPDIR=" + tk.tmp},
		Home:     tk.home,
		Tmp:      tk.tmp,
		Timeout:  60 * time.Second,
	}
}

type outcome struct {
	stdout, stderr string
	res            Result
	err            error
}

func run(t *testing.T, r Runner, s Spec) outcome {
	t.Helper()
	var out, errOut bytes.Buffer
	s.Stdout, s.Stderr = &out, &errOut
	res, err := r.Run(context.Background(), s)
	return outcome{out.String(), errOut.String(), res, err}
}

// mustRun runs s and fails unless the command exited 0.
func mustRun(t *testing.T, r Runner, s Spec) string {
	t.Helper()
	o := run(t, r, s)
	if o.err != nil || o.res.Exit != 0 {
		t.Fatalf("%q: exit %d err %v\nstdout:\n%s\nstderr:\n%s", s.Shell, o.res.Exit, o.err, o.stdout, o.stderr)
	}
	return o.stdout
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// 1. Only the scope exists.
func TestNSScopeOnly(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "alpha", "secret.txt": "hidden"}, []string{"a.txt"})
	out := mustRun(t, r, tk.spec(`cat a.txt; echo; test -e secret.txt && echo SECRET; test -e .git && echo GIT; test -e "$R/.git" && echo GIT2; ls -A`))
	t.Logf("output:\n%s", out)
	want := []string{"alpha", "a.txt"}
	if got := lines(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// 2. The view is at the repository's path.
func TestNSRepoPath(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"sub/b.txt": "b"}, []string{"sub"})
	s := tk.spec(`pwd; realpath b.txt`)
	s.Cwd = "sub"
	got := lines(mustRun(t, r, s))
	want := []string{filepath.Join(tk.repo, "sub"), filepath.Join(tk.repo, "sub", "b.txt")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// 3. Reads are tracked through the sandbox.
func TestNSTracking(t *testing.T) {
	r := nsOrSkip(t)
	files := map[string]string{"a.txt": "a", "b.txt": "b", "sub/c.txt": "c", "other/d.txt": "d"}
	tk := newTask(t, files, []string{"**"})
	mustRun(t, r, tk.spec(`cat a.txt >/dev/null`))
	u, err := tk.view.Probe()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(u.Read, []string{"a.txt"}) {
		t.Fatalf("read %q, want [a.txt]", u.Read)
	}

	tk = newTask(t, files, []string{"**"})
	mustRun(t, r, tk.spec(`ls sub >/dev/null`))
	if u, err = tk.view.Probe(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(u.Listed, []string{"sub"}) || len(u.Read) != 0 {
		t.Fatalf("listed %q read %q, want listed [sub] and nothing read", u.Listed, u.Read)
	}
}

// 4. The host's home and other host paths are invisible; HOME is empty.
func TestNSHostInvisible(t *testing.T) {
	r := nsOrSkip(t)
	secretDir := t.TempDir()
	canary := filepath.Join(secretDir, "canary.txt")
	if err := os.WriteFile(canary, []byte("canary"), 0o644); err != nil {
		t.Fatal(err)
	}
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	realHome, _ := os.UserHomeDir()
	paths := []string{canary, secretDir, filepath.Join(realHome, ".bashrc"), filepath.Join(realHome, ".ssh"),
		"/root", "/var", "/run", "/mnt", "/srv", "/sys", "/Users", "/boot", "/media",
		filepath.Dir(tk.view.Dir) + "/../snap"}
	var sh strings.Builder
	for _, p := range paths {
		if strings.HasPrefix(tk.repo, p+"/") || strings.HasPrefix(tk.dir, p+"/") {
			continue // an ancestor of the repository exists inside by design
		}
		fmt.Fprintf(&sh, "test -e %q && echo VISIBLE %q\n", p, p)
	}
	sh.WriteString(`echo home-entries $(ls -A "$HOME" | wc -l); touch "$HOME/x" && echo home-writable`)
	out := mustRun(t, r, tk.spec(sh.String()))
	t.Logf("output:\n%s", out)
	if got, want := lines(out), []string{"home-entries 0", "home-writable"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// 5. The caller's environment and the host's processes are unreachable.
func TestNSEnvironmentAndProcesses(t *testing.T) {
	r := nsOrSkip(t)
	canary := fmt.Sprintf("canary-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Setenv("DEJAMO_TEST_CANARY", canary)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	out := mustRun(t, r, tk.spec(fmt.Sprintf(`
env | grep -c %[1]s
for f in /proc/[0-9]*/environ; do cat "$f" 2>/dev/null; done | tr '\0' '\n' | grep -c %[1]s
echo pids: $(ls /proc | grep -E '^[0-9]+$' | sort -n | tr '\n' ' ')
echo cmd1: $(tr '\0' ' ' < /proc/1/cmdline)
true`, canary)))
	t.Logf("output:\n%s", out)
	l := lines(out)
	if len(l) != 4 || l[0] != "0" || l[1] != "0" {
		t.Fatalf("canary visible or bad output: %q", l)
	}
	pids := strings.Fields(strings.TrimPrefix(l[2], "pids:"))
	if len(pids) == 0 || pids[0] != "1" || len(pids) > 8 {
		t.Fatalf("unexpected pids %q", pids)
	}
	for _, p := range pids {
		if n, _ := strconv.Atoi(p); n > 50 {
			t.Fatalf("pid %d looks like a host pid: %q", n, pids)
		}
	}
	if got := strings.Fields(strings.TrimPrefix(l[3], "cmd1:")); len(got) != 2 || got[1] != initArg {
		t.Fatalf("pid 1 is %q, want the init", got)
	}
}

// 6. The task runs with the caller's ids and no privileges.
func TestNSIdentity(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	out := mustRun(t, r, tk.spec(`
id -u; id -g
grep ^CapEff: /proc/self/status | tr -d '\t'
grep ^NoNewPrivs: /proc/self/status | tr -d '\t'
for b in /usr/bin/sudo /usr/bin/su /bin/su; do
  if [ -u "$b" ]; then echo "setuid $b: $("$b" -n id -u 2>/dev/null </dev/null || "$b" -c 'id -u' 2>/dev/null </dev/null || echo refused)"; fi
done`))
	t.Logf("output:\n%s", out)
	l := lines(out)
	if len(l) < 4 {
		t.Fatalf("short output %q", l)
	}
	if l[0] != strconv.Itoa(os.Getuid()) || l[1] != strconv.Itoa(os.Getgid()) {
		t.Fatalf("ids %q %q, want %d %d", l[0], l[1], os.Getuid(), os.Getgid())
	}
	if l[2] != "CapEff:0000000000000000" {
		t.Fatalf("capabilities: %q", l[2])
	}
	if l[3] != "NoNewPrivs:1" {
		t.Fatalf("no_new_privs: %q", l[3])
	}
	if os.Getuid() != 0 {
		for _, s := range l[4:] {
			if strings.HasSuffix(s, ": 0") {
				t.Fatalf("setuid binary gave root: %q", s)
			}
		}
		if len(l) == 4 {
			t.Log("no setuid binary found to try")
		}
	}
}

// 7. System directories are read-only; the view, /tmp and $TMPDIR are not.
func TestNSWritability(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	out := mustRun(t, r, tk.spec(`
touch /usr/x 2>/dev/null && echo usr-writable
touch /etc/x 2>/dev/null && echo etc-writable
touch /x 2>/dev/null && echo root-writable
echo made > new.txt && echo view-ok
echo t > /tmp/t1 && echo tmp-ok
echo t > "$TMPDIR/t2" && echo tmpdir-ok`))
	if got, want := lines(out), []string{"view-ok", "tmp-ok", "tmpdir-ok"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if b, err := os.ReadFile(filepath.Join(tk.view.Dir, "new.txt")); err != nil || string(b) != "made\n" {
		t.Fatalf("view write not visible on the host: %q %v", b, err)
	}
	for _, n := range []string{"t1", "t2"} {
		if _, err := os.Stat(filepath.Join(tk.tmp, n)); err != nil {
			t.Fatalf("tmp write not visible on the host: %v", err)
		}
	}
}

// 8. Dependency directories of the real repository appear in place.
func TestNSMounts(t *testing.T) {
	r := nsOrSkip(t)
	files := map[string]string{
		".gitignore":                     "node_modules/\n",
		"package.json":                   "{}",
		"packages/a/package.json":        "{}",
		"node_modules/dep/index.js":      "top",
		"packages/a/node_modules/x/x.js": "nested",
	}
	tk := newTask(t, files, []string{"**"}, "node_modules")
	s := tk.spec(`
cat node_modules/dep/index.js; echo
cat packages/a/node_modules/x/x.js; echo
if echo cache > node_modules/written.txt 2>/dev/null; then echo wrote; else echo readonly; fi
cat node_modules/written.txt 2>/dev/null; true
grep -E ' (overlay|[^ ]*node_modules) ' /proc/self/mountinfo | awk '{print $5, $9}'`)
	s.Mounts = []string{"node_modules", "packages/a/node_modules", "packages/missing/node_modules"}
	out := mustRun(t, r, s)
	t.Logf("output:\n%s", out)
	l := lines(out)
	if len(l) < 3 || l[0] != "top" || l[1] != "nested" {
		t.Fatalf("mounts not readable: %q", l)
	}
	switch l[2] {
	case "wrote":
		t.Log("dependency mounts: overlay")
		if !strings.Contains(out, "overlay") {
			t.Fatalf("write succeeded without an overlay")
		}
	case "readonly":
		t.Log("dependency mounts: read-only bind (overlay unavailable)")
	}
	if _, err := os.Stat(filepath.Join(tk.repo, "node_modules", "written.txt")); err == nil {
		t.Fatal("the task's write reached the real node_modules")
	}

	// MountRoot moves where the sources are looked up.
	installed := t.TempDir()
	if err := os.MkdirAll(filepath.Join(installed, "node_modules", "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(installed, "node_modules", "dep", "index.js"), []byte("installed"), 0o644)
	tk = newTask(t, files, []string{"**"}, "node_modules")
	s = tk.spec(`cat node_modules/dep/index.js`)
	s.Mounts = []string{"node_modules"}
	s.MountRoot = installed
	if out := mustRun(t, r, s); out != "installed" {
		t.Fatalf("MountRoot ignored: %q", out)
	}

	// A mount point that passes through a symlink in the view is refused.
	tk = newTask(t, files, []string{"**"}, "node_modules")
	outside := t.TempDir()
	pa := filepath.Join(tk.view.Dir, "packages", "a")
	if err := os.RemoveAll(pa); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, pa); err != nil {
		t.Fatal(err)
	}
	s = tk.spec(`echo ran`)
	s.Mounts = []string{"packages/a/node_modules"}
	o := run(t, r, s)
	if o.err == nil || !strings.Contains(o.err.Error(), "symlink") || strings.Contains(o.stdout, "ran") {
		t.Fatalf("symlinked mount point accepted: err=%v stdout=%q", o.err, o.stdout)
	}
	t.Logf("refused: %v", o.err)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("set-up created %v outside the view", entries)
	}

	// A real source that is a symlink is refused.
	elsewhere := t.TempDir()
	os.WriteFile(filepath.Join(elsewhere, "f"), []byte("x"), 0o644)
	tk = newTask(t, map[string]string{"a.txt": "a", "node_modules": "->" + elsewhere}, []string{"a.txt"}, "node_modules")
	s = tk.spec(`echo ran`)
	s.Mounts = []string{"node_modules"}
	o = run(t, r, s)
	if o.err == nil || !strings.Contains(o.err.Error(), "symlink") || strings.Contains(o.stdout, "ran") {
		t.Fatalf("symlinked source accepted: err=%v stdout=%q", o.err, o.stdout)
	}
	t.Logf("refused: %v", o.err)
}

// 9. No network unless asked for.
func TestNSNetwork(t *testing.T) {
	r := nsOrSkip(t)
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no bash for /dev/tcp")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("hello\n"))
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	sh := fmt.Sprintf(`
echo $(tail -n +3 /proc/net/dev | cut -d: -f1)
if timeout 5 bash -c 'exec 3<>/dev/tcp/127.0.0.1/%d && head -1 <&3' 2>/dev/null; then :; else echo no-connection; fi`, port)

	out := mustRun(t, r, tk.spec(sh))
	t.Logf("isolated:\n%s", out)
	l := lines(out)
	if len(l) != 2 || l[0] != "lo" || l[1] != "no-connection" {
		t.Fatalf("network not isolated: %q", l)
	}

	s := tk.spec(sh)
	s.Network = true
	out = mustRun(t, r, s)
	t.Logf("with network:\n%s", out)
	if l := lines(out); len(l) != 2 || l[1] != "hello" {
		t.Fatalf("network requested but unreachable: %q", l)
	}
}

// 10. Exit statuses.
func TestNSExitStatus(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	for _, c := range []struct {
		shell string
		want  int
	}{{"exit 0", 0}, {"exit 7", 7}, {"kill -TERM $$", 143}, {"no-such-command-dejamo", 127}} {
		o := run(t, r, tk.spec(c.shell))
		if o.err != nil || o.res.Exit != c.want || o.res.TimedOut {
			t.Errorf("%q: exit %d timedOut %v err %v (want %d); stderr %q", c.shell, o.res.Exit, o.res.TimedOut, o.err, c.want, o.stderr)
		}
	}
	s := tk.spec("sleep 30")
	s.Timeout = time.Second
	start := time.Now()
	o := run(t, r, s)
	if o.err != nil || o.res.Exit != 124 || !o.res.TimedOut {
		t.Errorf("timeout: %+v err %v", o.res, o.err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("timeout took %s", d)
	}
}

// hostHasProcess reports whether a host process has arg in its command line.
func hostHasProcess(arg string) bool {
	matches, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		for _, a := range bytes.Split(b, []byte{0}) {
			if string(a) == arg {
				return true
			}
		}
	}
	return false
}

func waitGone(t *testing.T, arg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for hostHasProcess(arg) {
		if time.Now().After(deadline) {
			t.Fatalf("a process with %q survived the sandbox", arg)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 11. Nothing survives the task.
func TestNSNoSurvivors(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	n := 900000 + os.Getpid()%90000
	arg := strconv.Itoa(n)
	o := run(t, r, tk.spec(fmt.Sprintf("sleep %s & sleep %s </dev/null >/dev/null 2>&1 & exit 0", arg, arg)))
	if o.err != nil || o.res.Exit != 0 {
		t.Fatalf("%+v %v", o.res, o.err)
	}
	waitGone(t, arg)

	arg2 := strconv.Itoa(n + 1)
	s := tk.spec(fmt.Sprintf("trap '' TERM; sleep %s & sleep 30", arg2))
	s.Timeout = time.Second
	o = run(t, r, s)
	if !o.res.TimedOut || o.res.Exit != 124 {
		t.Fatalf("%+v %v", o.res, o.err)
	}
	waitGone(t, arg2)
}

// 12. Output streams and the exact environment.
func TestNSStreamsAndEnv(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	s := tk.spec(`echo to-out; echo to-err >&2; env`)
	s.Env = append(s.Env, "DEJAMO_X=1")
	o := run(t, r, s)
	if o.err != nil || o.res.Exit != 0 {
		t.Fatalf("%+v %v %s", o.res, o.err, o.stderr)
	}
	if o.stderr != "to-err\n" {
		t.Fatalf("stderr %q", o.stderr)
	}
	got := lines(o.stdout)
	if got[0] != "to-out" {
		t.Fatalf("stdout %q", got)
	}
	got = got[1:]
	got = withoutShellVars(got)
	want := append(append([]string{}, s.Env...), "PWD="+tk.repo)
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment\n got %q\nwant %q", got, want)
	}
}

// 13. Sandboxes run side by side.
func TestNSConcurrent(t *testing.T) {
	r := nsOrSkip(t)
	var wg sync.WaitGroup
	errs := make([]string, 8)
	tasks := make([]*task, 8)
	for i := range tasks {
		tasks[i] = newTask(t, map[string]string{"a.txt": strconv.Itoa(i)}, []string{"**"})
	}
	for i := range tasks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out, errOut bytes.Buffer
			s := tasks[i].spec(`cat a.txt; sleep 0.3`)
			s.Stdout, s.Stderr = &out, &errOut
			res, err := r.Run(context.Background(), s)
			if err != nil || res.Exit != 0 || out.String() != strconv.Itoa(i) {
				errs[i] = fmt.Sprintf("sandbox %d: %+v %v %q %q", i, res, err, out.String(), errOut.String())
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		if e != "" {
			t.Error(e)
		}
	}
}

// 14. Escape attempts fail.
func TestNSEscapes(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	s := tk.spec(`
try() { if eval "$1" >/dev/null 2>&1; then echo "ESCAPED: $1"; else echo "blocked: $1"; fi; }
try 'mount -t tmpfs x /tmp'
try 'unshare -U true'
try 'unshare -Urm mount -t tmpfs x /tmp'
try 'unshare -m true'
try 'ls /proc/1/root/'
try 'test -e /proc/1/root/var'
try 'test -e /proc/self/root/var'
try 'cat /proc/1/environ'
try 'echo x > /proc/sys/kernel/hostname'
try 'echo 9 > /proc/sys/user/max_user_namespaces'
try 'echo h > /proc/sysrq-trigger'
try 'echo 1 > /proc/sys/vm/drop_caches'
try 'head -c1 /proc/kcore | grep -q .'
try 'hostname evil'
try 'ls /sys/fs'
try 'chroot / true'
echo hostname: $(cat /proc/sys/kernel/hostname)
echo ---
cat /proc/self/mountinfo`)
	s.Mounts = nil
	out := mustRun(t, r, s)
	t.Logf("output:\n%s", out)
	head, mountinfo, _ := strings.Cut(out, "---\n")
	if strings.Contains(head, "ESCAPED") {
		t.Errorf("escape succeeded")
	}
	if !strings.Contains(head, "hostname: dejamo") {
		t.Errorf("host name not set")
	}
	allowed := map[string]bool{"/": true, "/usr": true, "/etc": true, "/opt": true, "/nix": true, "/sbin": true,
		"/proc": true, "/dev": true, "/dev/shm": true, "/tmp": true,
		tk.repo: true, tk.tmp: true, tk.home: true}
	for _, d := range devNodes {
		allowed["/dev/"+d] = true
	}
	for _, l := range lines(mountinfo) {
		f := strings.Fields(l)
		if len(f) < 5 {
			t.Fatalf("bad mountinfo line %q", l)
		}
		mp := f[4]
		if strings.HasPrefix(mp, "/proc/") {
			continue // masks over /proc (see maskProc)
		}
		if mp == tk.repo && (!strings.Contains(f[5], "nosuid") || !strings.Contains(f[5], "nodev") || strings.Contains(f[5], "noatime") || !strings.HasPrefix(f[5], "rw")) {
			t.Errorf("view mount options %q, want rw,nosuid,nodev without noatime", f[5])
		}
		ok := allowed[mp]
		for _, sys := range []string{"/usr/", "/etc/", "/opt/", "/nix/"} {
			// Submounts of the read-only system directories (e.g. /usr
			// being its own file system somewhere) come along with MS_REC.
			ok = ok || strings.HasPrefix(mp, sys)
		}
		if !ok {
			t.Errorf("unexpected mount point %q in %q", mp, l)
		}
	}
}

// The caller's session keyring is not reachable from the task.
func TestNSKeyring(t *testing.T) {
	r := nsOrSkip(t)
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("no python3 to call keyctl from inside")
	}
	nr := map[string]int{"arm64": 219, "amd64": 250}[runtime.GOARCH]
	if nr == 0 {
		t.Skip("keyctl syscall number unknown for " + runtime.GOARCH)
	}
	desc := fmt.Sprintf("dejamo-canary-%d", os.Getpid())
	id, err := unix.AddKey("user", desc, []byte("secret"), unix.KEY_SPEC_SESSION_KEYRING)
	if err != nil {
		t.Skipf("cannot add a key: %v", err)
	}
	defer unix.KeyctlInt(unix.KEYCTL_UNLINK, id, unix.KEY_SPEC_SESSION_KEYRING, 0, 0)
	search := func() string {
		return fmt.Sprintf(`python3 -c 'import ctypes; l = ctypes.CDLL(None, use_errno=True); print(l.syscall(%d, %d, %d, b"user", b"%s", 0))'`,
			nr, unix.KEYCTL_SEARCH, unix.KEY_SPEC_SESSION_KEYRING, desc)
	}
	// The search must work outside, or the check below proves nothing.
	if out, err := exec.Command("sh", "-c", search()).Output(); err != nil || strings.TrimSpace(string(out)) == "-1" {
		t.Skipf("key not found from a plain child (%q, %v): no inherited session keyring to test", out, err)
	}
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	out := strings.TrimSpace(mustRun(t, r, tk.spec(search())))
	if out != "-1" {
		t.Fatalf("the task found the caller's key: %q", out)
	}
}

// tmpBase returns a new directory below /tmp itself, whatever TMPDIR says.
func tmpBase(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "dejamo-under-tmp-")
	if err != nil {
		t.Skipf("no /tmp: %v", err)
	}
	t.Cleanup(func() { removeAll(d) })
	return d
}

// 15. A repository or a task directory below /tmp is not hidden by the
// binding of the task's temporary directory over /tmp.
func TestNSUnderTmp(t *testing.T) {
	r := nsOrSkip(t)
	for _, c := range []struct {
		name                 string
		repoInTmp, taskInTmp bool
	}{{"repo", true, false}, {"task", false, true}, {"both", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			repoBase, taskBase := t.TempDir(), t.TempDir()
			if c.repoInTmp {
				repoBase = tmpBase(t)
			}
			if c.taskInTmp {
				taskBase = tmpBase(t)
			}
			tk := newTaskAt(t, repoBase, taskBase, map[string]string{"sub/a.txt": "alpha"}, []string{"**"})
			s := tk.spec(`cat a.txt; echo; pwd; echo h > "$HOME/h" && echo home-ok; echo t > /tmp/t1 && echo tmp-ok; echo t > "$TMPDIR/t2" && echo tmpdir-ok`)
			s.Cwd = "sub"
			out := mustRun(t, r, s)
			want := []string{"alpha", filepath.Join(tk.repo, "sub"), "home-ok", "tmp-ok", "tmpdir-ok"}
			if got := lines(out); !reflect.DeepEqual(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
			for _, p := range []string{filepath.Join(tk.home, "h"), filepath.Join(tk.tmp, "t1"), filepath.Join(tk.tmp, "t2")} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("write not visible on the host: %v", err)
				}
			}
		})
	}
}

// 16. The self-test passes wherever TMPDIR points, /tmp included.
func TestNSSelfTestTmpdir(t *testing.T) {
	nsOrSkip(t)
	for _, dir := range []string{"", "/tmp", t.TempDir()} {
		t.Setenv("TMPDIR", dir)
		if err := selfTest(); err != nil {
			t.Errorf("TMPDIR=%q: %v", dir, err)
		}
	}
}
