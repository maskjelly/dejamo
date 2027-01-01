package sandbox

// A check must not reach the terminal dejamo runs in, must read nothing on
// standard input, must inherit no descriptor but its standard streams, and
// must be gone, with everything it started, soon after it is stopped. These
// tests run on every runner this machine has (testRunners).

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	testHelpers["ttyrun"] = helperTTYRun
}

// namedRunner is a runner under test.
type namedRunner struct {
	name string
	r    Runner
}

// runnerSpec is a Spec usable by every runner: the view is the repository.
func runnerSpec(t *testing.T, shell string) Spec {
	t.Helper()
	s := viewSpec(t, shell)
	s.Name = "tty-test"
	return s
}

func runWith(t *testing.T, r Runner, s Spec) (string, Result) {
	t.Helper()
	var out bytes.Buffer
	s.Stdout, s.Stderr = &out, &out
	res, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatalf("%q: %v\n%s", s.Shell, err, out.String())
	}
	return out.String(), res
}

// Standard input is the null device even when dejamo's own is something
// else: here a pipe holding a line.
func TestStdinIsNull(t *testing.T) {
	for _, nr := range testRunners(t) {
		t.Run(nr.name, func(t *testing.T) {
			restore := replaceStdin(t, "LEAKED-INPUT\n")
			s := runnerSpec(t, `if read -r line; then echo "read:$line"; else echo eof; fi
if test -t 0; then echo tty; else echo notty; fi`)
			s.Timeout = 10 * time.Second
			start := time.Now()
			out, res := runWith(t, nr.r, s)
			restore()
			if res.Exit != 0 {
				t.Fatalf("%+v %s", res, out)
			}
			if got := strings.Fields(out); len(got) != 2 || got[0] != "eof" || got[1] != "notty" {
				t.Fatalf("output %q, want eof and notty", out)
			}
			t.Logf("%s: %q in %s", nr.name, out, time.Since(start).Round(time.Millisecond))
		})
	}
}

// replaceStdin puts a pipe holding data on this process's descriptor 0
// and returns the function that puts the old one back.
func replaceStdin(t *testing.T, data string) func() {
	t.Helper()
	saved, err := unix.Dup(0)
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString(data)
	w.Close()
	if err := unix.Dup2(int(r.Fd()), 0); err != nil {
		t.Fatal(err)
	}
	r.Close()
	done := false
	restore := func() {
		if !done {
			done = true
			unix.Dup2(saved, 0)
			unix.Close(saved)
		}
	}
	t.Cleanup(restore)
	return restore
}

// fdList prints the check's descriptors above 2 that are open.
var fdList = map[string]string{
	"linux":  `for f in /proc/self/fd/*; do n=${f##*/}; if [ "$n" -gt 2 ] && [ -e "$f" ]; then echo "fd $n"; fi; done; echo listed`,
	"darwin": `for f in /dev/fd/*; do n=${f##*/}; if [ "$n" -gt 2 ] && [ -e "$f" ]; then echo "fd $n"; fi; done; echo listed`,
}

// No descriptor of dejamo's reaches the check, also one dejamo inherited
// without close-on-exec.
func TestNoInheritedFDs(t *testing.T) {
	shell, ok := fdList[runtime.GOOS]
	if !ok {
		t.Skip("no descriptor listing for " + runtime.GOOS)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "leak"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, nr := range testRunners(t) {
		t.Run(nr.name, func(t *testing.T) {
			// dup gives a descriptor without close-on-exec, as one
			// inherited from dejamo's parent would be.
			leak, err := unix.Dup(int(f.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(leak)
			if fl, err := unix.FcntlInt(uintptr(leak), unix.F_GETFD, 0); err != nil || fl&unix.FD_CLOEXEC != 0 {
				t.Fatalf("test descriptor %d: flags %d %v", leak, fl, err)
			}
			out, res := runWith(t, nr.r, runnerSpec(t, shell))
			if res.Exit != 0 {
				t.Fatalf("%+v %s", res, out)
			}
			if got := strings.TrimSpace(out); got != "listed" {
				t.Fatalf("descriptors above 2 open in the check (dejamo's leaked one is %d):\n%s", leak, out)
			}
			t.Logf("%s: leaked descriptor %d not inherited; output %q", nr.name, leak, strings.TrimSpace(out))
		})
	}
}

// stopShells start grandchildren that ignore SIGTERM and signal readiness
// with a file. "detached" ones do not hold the check's output, so nothing
// keeps Wait from returning once the shell has died; "attached" adds one
// that does.
var stopShells = map[string]struct {
	shell    string
	children int
}{
	"detached": {`( trap '' TERM; exec sleep %[1]s ) >/dev/null 2>&1 </dev/null &
( trap '' TERM; exec sleep %[1]s ) >/dev/null 2>&1 </dev/null &
echo ready > ready
sleep 300`, 2},
	"attached": {`( trap '' TERM; exec sleep %[1]s ) >/dev/null 2>&1 </dev/null &
( trap '' TERM; exec sleep %[1]s ) &
echo ready > ready
sleep 300`, 2},
}

// Cancelling the context, or the timeout, ends the check and everything
// it started, including processes that ignore SIGTERM.
func TestStopKillsTree(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("no ps")
	}
	for i, nr := range testRunners(t) {
		for j, c := range []struct{ how, kids string }{{"cancel", "detached"}, {"timeout", "detached"}, {"cancel", "attached"}, {"timeout", "attached"}} {
			how, sh := c.how, stopShells[c.kids]
			t.Run(nr.name+"/"+how+"/"+c.kids, func(t *testing.T) {
				arg := strconv.Itoa(800000 + (os.Getpid()%9000)*10 + i*4 + j)
				s := runnerSpec(t, fmt.Sprintf(sh.shell, arg))
				ready := filepath.Join(s.ViewRoot, "ready")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if how == "timeout" {
					s.Timeout = 2 * time.Second
				}
				var out bytes.Buffer
				s.Stdout, s.Stderr = &out, &out
				type ran struct {
					res Result
					err error
				}
				ch := make(chan ran, 1)
				go func() {
					res, err := nr.r.Run(ctx, s)
					ch <- ran{res, err}
				}()
				deadline := time.Now().Add(20 * time.Second)
				for {
					if _, err := os.Stat(ready); err == nil && countSleeps(t, arg) == sh.children {
						break
					}
					if time.Now().After(deadline) {
						cancel()
						t.Fatalf("the check did not start its grandchildren (%d running); output %q", countSleeps(t, arg), out.String())
					}
					time.Sleep(20 * time.Millisecond)
				}
				stopped := time.Now()
				if how == "cancel" {
					cancel()
				}
				var got ran
				select {
				case got = <-ch:
				case <-time.After(stopGrace + goneWait + 15*time.Second):
					t.Fatal("Run did not return")
				}
				took := time.Since(stopped)
				if got.err != nil {
					t.Fatalf("%v", got.err)
				}
				if how == "timeout" && (!got.res.TimedOut || got.res.Exit != 124) {
					t.Fatalf("%+v, want a timeout", got.res)
				}
				if how == "cancel" && got.res.TimedOut {
					t.Fatalf("%+v, want no timeout", got.res)
				}
				if n := countSleeps(t, arg); n != 0 {
					t.Fatalf("%d grandchildren survived %s (Run returned after %s)", n, how, took)
				}
				if limit := stopGrace + goneWait + 3*time.Second; took > limit {
					t.Fatalf("took %s, more than %s", took, limit)
				}
				t.Logf("%s/%s/%s: %+v, Run returned %s after the stop, no grandchild left", nr.name, how, c.kids, got.res, took.Round(time.Millisecond))
			})
		}
	}
}

// countSleeps counts running processes "sleep arg" on this machine
// (sandboxed ones included: a pid namespace is visible from outside).
func countSleeps(t *testing.T, arg string) int {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-ww", "-o", "stat=,command=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 3 && !strings.HasPrefix(f[0], "Z") && filepath.Base(f[1]) == "sleep" && f[2] == arg {
			n++
		}
	}
	return n
}

// ttyShell reports what the check can see of a terminal.
const ttyShell = `if (exec 3<>/dev/tty) 2>/dev/null; then echo devtty=open; else echo devtty=closed; fi
if test -e /dev/tty; then echo devtty-exists=yes; else echo devtty-exists=no; fi
if test -t 0 || test -t 1 || test -t 2; then echo stdio=tty; else echo stdio=notty; fi
if tty >/dev/null 2>&1; then echo ttycmd=tty; else echo ttycmd=notty; fi
echo ps-tty=$(ps -o tty= -p $$)
echo ps-stat=$(ps -o stat= -p $$)
if test -r /proc/self/stat; then echo procstat=$(cut -d' ' -f6,7 /proc/self/stat | tr ' ' ,); fi
true`

// The check has no controlling terminal even when dejamo has one: the test
// runs the runner in a helper under script(1), which gives it a pseudo-
// terminal as its controlling terminal.
func TestNoControllingTerminal(t *testing.T) {
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("no script(1) to provide a terminal")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, nr := range testRunners(t) {
		t.Run(nr.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			args := []string{exe, helperArg, "ttyrun", nr.name, res}
			var cmd *exec.Cmd
			if runtime.GOOS == "linux" {
				cmd = exec.Command("script", "-qec", strings.Join(args, " "), "/dev/null")
			} else {
				cmd = exec.Command("script", append([]string{"-q", "/dev/null"}, args...)...)
			}
			cmd.Stdin = nil
			ptyOut, err := cmd.CombinedOutput()
			b, rerr := os.ReadFile(res)
			if err != nil || rerr != nil {
				t.Fatalf("helper: %v %v\n%s\n%s", err, rerr, ptyOut, b)
			}
			kv := map[string]string{}
			for _, l := range strings.Split(string(b), "\n") {
				k, v, _ := strings.Cut(l, "=")
				kv[k] = strings.TrimSpace(v)
			}
			t.Logf("%s:\n%s", nr.name, b)
			if kv["helper-tty"] != "open" {
				t.Fatalf("the helper itself has no terminal, the test proves nothing: %q", kv["helper-tty"])
			}
			for k, want := range map[string]string{"devtty": "closed", "stdio": "notty", "ttycmd": "notty", "exit": "0"} {
				if kv[k] != want {
					t.Errorf("%s=%q, want %q", k, kv[k], want)
				}
			}
			if nr.name == "ns" && kv["devtty-exists"] != "no" {
				t.Errorf("/dev/tty exists in the sandbox")
			}
			if tt := kv["ps-tty"]; tt != "?" && tt != "??" {
				t.Errorf("ps reports terminal %q for the check", tt)
			}
			if !strings.Contains(kv["ps-stat"], "s") {
				t.Errorf("the check's shell is not a session leader: stat %q", kv["ps-stat"])
			}
			if ps, ok := kv["procstat"]; ok || runtime.GOOS == "linux" {
				sid, ttyNr, _ := strings.Cut(ps, ",")
				if ttyNr != "0" {
					t.Errorf("tty_nr %q, want 0", ttyNr)
				}
				if sid == "0" || sid == "" || sid == kv["helper-sid"] {
					t.Errorf("check session %q, helper session %q: want a session of its own", sid, kv["helper-sid"])
				}
			}
		})
	}
}

// helperTTYRun runs ttyShell through the runner args[0] and writes what it
// printed, with what the helper itself has, to the file args[1]. It runs
// under script(1), so its own controlling terminal is a pseudo-terminal.
func helperTTYRun(args []string) int {
	var b strings.Builder
	defer func() { os.WriteFile(args[1], []byte(b.String()), 0o644) }()
	if fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_CLOEXEC, 0); err == nil {
		b.WriteString("helper-tty=open\n")
		unix.Close(fd)
	} else {
		fmt.Fprintf(&b, "helper-tty=%v\n", err)
	}
	sid, _ := unix.Getsid(0)
	fmt.Fprintf(&b, "helper-sid=%d\n", sid)
	var r Runner
	var err error
	switch args[0] {
	case "view":
		r = viewRunner{}
	case "ns":
		r, err = Select("ns")
	default:
		err = fmt.Errorf("unknown runner %q", args[0])
	}
	if err != nil {
		fmt.Fprintf(&b, "error=%v\n", err)
		return 1
	}
	dir, err := os.MkdirTemp("", "dejamo-tty-")
	if err != nil {
		fmt.Fprintf(&b, "error=%v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)
	view, tmp := filepath.Join(dir, "repo"), filepath.Join(dir, "tmp")
	os.Mkdir(view, 0o755)
	os.Mkdir(tmp, 0o755)
	var out bytes.Buffer
	res, err := r.Run(context.Background(), Spec{
		Name: "tty", ViewRoot: view, RepoRoot: view, Shell: ttyShell, Tmp: tmp,
		Env:    []string{"PATH=/usr/bin:/bin"},
		Stdout: &out, Stderr: &out, Timeout: 30 * time.Second,
	})
	b.WriteString(out.String())
	fmt.Fprintf(&b, "exit=%d\n", res.Exit)
	if err != nil {
		fmt.Fprintf(&b, "error=%v\n", err)
		return 1
	}
	return 0
}
