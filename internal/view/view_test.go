package view_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/view"
)

// ---------------------------------------------------------------- helpers

func isolateGit(t *testing.T) {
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
}

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func put(t *testing.T, root, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, root, target, rel string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// echoEnv makes a copy of the test binary act as the helper program, where
// no Go toolchain is installed to build one (a test machine that only got
// the cross-compiled test binary).
const echoEnv = "DEJAMO_VIEW_TEST_ECHO"

func TestMain(m *testing.M) {
	if os.Getenv(echoEnv) == "1" {
		fmt.Println(strings.Join(os.Args[1:], " "))
		os.Exit(0)
	}
	code := m.Run()
	if helperPath != "" {
		os.RemoveAll(filepath.Dir(helperPath))
	}
	os.Exit(code)
}

var (
	helperOnce sync.Once
	helperPath string
	helperErr  error
)

// helperBinary builds a tiny native program that echoes its arguments.
// System binaries cannot be used: macOS refuses to run a copy of a platform
// binary from another location.
func helperBinary(t *testing.T) string {
	t.Helper()
	helperOnce.Do(func() {
		dir, err := os.MkdirTemp("", "dejamo-helper-")
		if err != nil {
			helperErr = err
			return
		}
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module helper\ngo 1.21\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"strings\"\n)\n\nfunc main() { fmt.Println(strings.Join(os.Args[1:], \" \")) }\n"), 0o644)
		helperPath = filepath.Join(dir, "echo")
		cmd := exec.Command("go", "build", "-o", helperPath, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err == nil {
			return
		}
		// No usable Go toolchain here: the test binary itself echoes.
		self, serr := os.Executable()
		if serr != nil {
			helperErr = fmt.Errorf("%v: %s; %v", err, out, serr)
			return
		}
		data, serr := os.ReadFile(self)
		if serr == nil {
			serr = os.WriteFile(helperPath, data, 0o755)
		}
		helperErr = serr
		os.Setenv(echoEnv, "1")
	})
	if helperErr != nil {
		t.Fatalf("building helper binary: %v", helperErr)
	}
	return helperPath
}

func copyFile(t *testing.T, src, root, rel string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, rel, data, 0o755)
}

// fixture is a work tree, its snapshot and the scope tasks run in.
type fixture struct {
	root  string
	snap  *snapshot.Snapshot
	scope *snapshot.Scoped
	links map[string]bool // scope paths that are symlinks
}

const bigSize = 3 << 20

func newFixture(t *testing.T) *fixture {
	t.Helper()
	isolateGit(t)
	root := filepath.Join(resolvedTempDir(t), "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, root, "git", "init", "-q")
	put(t, root, "src/a.txt", []byte("alpha needle\n"), 0o644)
	put(t, root, "src/b.txt", []byte("bravo\n"), 0o644)
	put(t, root, "src/empty", nil, 0o644)
	put(t, root, "src/sub/c.txt", []byte("charlie needle\n"), 0o644)
	put(t, root, "src/sub/d.txt", []byte("delta\n"), 0o644)
	put(t, root, "src/sub/deep/e.txt", []byte("echo\n"), 0o644)
	put(t, root, "src/script.sh", []byte("#!/bin/sh\necho script-ran\n"), 0o755)
	put(t, root, "src/big.bin", bytes.Repeat([]byte("0123456789abcdef"), bigSize/16), 0o644)
	copyFile(t, helperBinary(t), root, "src/tool")
	link(t, root, "src", "linkdir")
	link(t, root, "a.txt", "src/link.txt")
	put(t, root, "other/o.txt", []byte("outside\n"), 0o644)
	put(t, root, "top.txt", []byte("top\n"), 0o644)

	snap, err := snapshot.FromWorktree(root, filepath.Join(t.TempDir(), "base"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sc := snap.Scope(glob.MustCompile([]string{"src", "linkdir"}))
	return &fixture{root: root, snap: snap, scope: sc, links: map[string]bool{"linkdir": true, "src/link.txt": true}}
}

func (f *fixture) view(t *testing.T) *view.View {
	t.Helper()
	v, err := view.Materialize(f.scope, filepath.Join(resolvedTempDir(t), "view"))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func probe(t *testing.T, v *view.View) view.Usage {
	t.Helper()
	u, err := v.Probe()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// fileReads drops symlinks, which Probe always reports.
func (f *fixture) fileReads(u view.Usage) []string {
	var out []string
	for _, p := range u.Read {
		if !f.links[p] {
			out = append(out, p)
		}
	}
	return out
}

func eq(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

func vp(v *view.View, rel string) string { return filepath.Join(v.Dir, filepath.FromSlash(rel)) }

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	return run(t, dir, "/bin/sh", "-c", script)
}

// ------------------------------------------------------------ materialize

func TestMaterialize(t *testing.T) {
	f := newFixture(t)
	v := f.view(t)

	for _, p := range f.scope.Paths() {
		e, _ := f.snap.Get(p)
		fi, err := os.Lstat(vp(v, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if f.links[p] {
			if fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s is not a symlink", p)
			}
			want, _ := os.Readlink(filepath.Join(f.root, p))
			if got, _ := os.Readlink(vp(v, p)); got != want {
				t.Errorf("%s -> %q, want %q", p, got, want)
			}
			continue
		}
		if fsx.WasAccessed(fi) {
			t.Errorf("%s starts read (atime %v)", p, fsx.Atime(fi))
		}
		if exec := fi.Mode()&0o100 != 0; exec != (e.ModeString() == "100755") {
			t.Errorf("%s: perm %v, git mode %s", p, fi.Mode(), e.ModeString())
		}
	}
	for _, d := range f.scope.Dirs() {
		fi, err := os.Lstat(vp(v, d))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() || fsx.WasAccessed(fi) {
			t.Errorf("dir %q: isdir=%v accessed=%v", d, fi.IsDir(), fsx.WasAccessed(fi))
		}
	}
	// Byte comparison after the atime checks, since it reads.
	for _, p := range f.scope.Paths() {
		if f.links[p] {
			continue
		}
		got, _ := os.ReadFile(vp(v, p))
		want, _ := os.ReadFile(filepath.Join(f.root, p))
		if !bytes.Equal(got, want) {
			t.Errorf("%s: bytes differ", p)
		}
	}
	// Nothing outside the scope.
	var all []string
	filepath.Walk(v.Dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(v.Dir, p)
		if rel != "." {
			all = append(all, filepath.ToSlash(rel))
		}
		return nil
	})
	allowed := map[string]bool{}
	for _, p := range f.scope.Paths() {
		allowed[p] = true
	}
	for _, d := range f.scope.Dirs() {
		allowed[d] = true
	}
	for _, p := range all {
		if !allowed[p] {
			t.Errorf("%s exists in the view but is not in scope", p)
		}
	}
	for _, p := range []string{"other", "top.txt", ".git"} {
		if _, err := os.Lstat(vp(v, p)); err == nil {
			t.Errorf("%s exists in view", p)
		}
	}
	// The snapshot's base directory is still unread after materializing.
	for _, p := range f.scope.Paths() {
		if f.links[p] {
			continue
		}
		fi, _ := os.Lstat(filepath.Join(f.snap.Dir, p))
		if fsx.WasAccessed(fi) {
			t.Errorf("materializing read base file %s", p)
		}
	}
}

func TestMaterializeTreeOnlyFails(t *testing.T) {
	isolateGit(t)
	root := resolvedTempDir(t)
	run(t, root, "git", "init", "-q")
	put(t, root, "a", []byte("a"), 0o644)
	run(t, root, "git", "add", "a")
	run(t, root, "git", "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-qm", "c")
	snap, err := snapshot.FromTree(root, "HEAD", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := view.Materialize(snap.Scope(glob.MustCompile([]string{"**"})), filepath.Join(t.TempDir(), "v")); err == nil {
		t.Fatal("Materialize of a tree-only snapshot succeeded")
	}
}

func TestProbeFreshView(t *testing.T) {
	f := newFixture(t)
	v := f.view(t)
	u := probe(t, v)
	if r := f.fileReads(u); len(r) != 0 {
		t.Errorf("fresh view reports reads %q", r)
	}
	if len(u.Listed) != 0 {
		t.Errorf("fresh view reports listings %q", u.Listed)
	}
	// Symlinks are always reported as read, by design.
	var links []string
	for _, p := range u.Read {
		if f.links[p] {
			links = append(links, p)
		}
	}
	if !eq(links, []string{"linkdir", "src/link.txt"}) {
		t.Errorf("symlinks reported %q", links)
	}
	// Probe itself is read-only: probing twice gives the same answer.
	if u2 := probe(t, v); !eq(u2.Read, u.Read) || !eq(u2.Listed, u.Listed) {
		t.Errorf("second probe differs: %+v", u2)
	}
	ev := v.Everything()
	if !eq(ev.Read, f.scope.Paths()) || !eq(ev.Listed, f.scope.Dirs()) {
		t.Errorf("Everything = %+v", ev)
	}
}

// ------------------------------------------------------------------ reads

type scenario struct {
	name string
	do   func(t *testing.T, v *view.View)
	// want lists the file reads expected (symlinks excluded). nil means
	// "report what happens".
	want []string
	// wantListed, if non-nil, is the exact listing set expected.
	wantListed []string
}

func runScenarios(t *testing.T, f *fixture, cases []scenario) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := f.view(t)
			c.do(t, v)
			u := probe(t, v)
			got := f.fileReads(u)
			t.Logf("observed: read=%q listed=%q", got, u.Listed)
			if c.want != nil && !eq(got, c.want) {
				t.Errorf("read %q, want %q", got, c.want)
			}
			if c.wantListed != nil && !eq(u.Listed, c.wantListed) {
				t.Errorf("listed %q, want %q", u.Listed, c.wantListed)
			}
		})
	}
}

var none = []string{}

func TestDetectedReads(t *testing.T) {
	f := newFixture(t)
	a := []string{"src/a.txt"}
	runScenarios(t, f, []scenario{
		{"os.ReadFile", func(t *testing.T, v *view.View) {
			if _, err := os.ReadFile(vp(v, "src/a.txt")); err != nil {
				t.Fatal(err)
			}
		}, a, none},
		{"os.ReadFile empty file", func(t *testing.T, v *view.View) {
			if _, err := os.ReadFile(vp(v, "src/empty")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/empty"}, none},
		{"cat", func(t *testing.T, v *view.View) { run(t, v.Dir, "cat", "src/a.txt") }, a, none},
		{"head -c 1", func(t *testing.T, v *view.View) { run(t, v.Dir, "head", "-c", "1", "src/a.txt") }, a, none},
		{"relative path from other cwd", func(t *testing.T, v *view.View) {
			run(t, vp(v, "src/sub/deep"), "cat", "../../a.txt")
		}, a, none},
		{"through symlinked dir", func(t *testing.T, v *view.View) {
			if out := run(t, v.Dir, "cat", "linkdir/a.txt"); !strings.Contains(out, "alpha") {
				t.Fatalf("read %q", out)
			}
		}, a, none},
		{"through file symlink", func(t *testing.T, v *view.View) { run(t, v.Dir, "cat", "src/link.txt") }, a, none},
		{"sh script.sh", func(t *testing.T, v *view.View) {
			if out := run(t, v.Dir, "sh", "src/script.sh"); !strings.Contains(out, "script-ran") {
				t.Fatalf("output %q", out)
			}
		}, []string{"src/script.sh"}, none},
		{"exec ./script.sh", func(t *testing.T, v *view.View) {
			if out := run(t, vp(v, "src"), "./script.sh"); !strings.Contains(out, "script-ran") {
				t.Fatalf("output %q", out)
			}
		}, []string{"src/script.sh"}, nil}, // see TestFirstExecListsParent
		{"exec compiled binary", func(t *testing.T, v *view.View) {
			if out := run(t, vp(v, "src"), "./tool", "hi"); strings.TrimSpace(out) != "hi" {
				t.Fatalf("output %q", out)
			}
		}, []string{"src/tool"}, nil}, // see TestFirstExecListsParent,
		{"mmap", func(t *testing.T, v *view.View) { mmapByte(t, vp(v, "src/a.txt"), 0) }, a, none},
		{"mmap big file far page", func(t *testing.T, v *view.View) { mmapByte(t, vp(v, "src/big.bin"), bigSize-1) }, []string{"src/big.bin"}, none},
		{"pread at offset", func(t *testing.T, v *view.View) {
			fh, err := os.Open(vp(v, "src/big.bin"))
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			b := make([]byte, 1)
			if _, err := fh.ReadAt(b, bigSize-1); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/big.bin"}, none},
		{"read past EOF only", func(t *testing.T, v *view.View) {
			fh, _ := os.Open(vp(v, "src/a.txt"))
			defer fh.Close()
			fh.ReadAt(make([]byte, 1), 1<<20)
		}, nil, none},
		{"plain read of >1MB file", func(t *testing.T, v *view.View) {
			if _, err := os.ReadFile(vp(v, "src/big.bin")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/big.bin"}, none},
		{"read via hard link outside view", func(t *testing.T, v *view.View) {
			hl := filepath.Join(t.TempDir(), "hl")
			if err := os.Link(vp(v, "src/a.txt"), hl); err != nil {
				t.Skip(err)
			}
			if _, err := os.ReadFile(hl); err != nil {
				t.Fatal(err)
			}
		}, a, none},
		{"grep -r", func(t *testing.T, v *view.View) {
			// grep exits 0 when it matches.
			out := run(t, v.Dir, "grep", "-r", "needle", "src/sub")
			if !strings.Contains(out, "charlie") {
				t.Fatalf("grep output %q", out)
			}
		}, []string{"src/sub/c.txt", "src/sub/d.txt", "src/sub/deep/e.txt"}, []string{"src/sub", "src/sub/deep"}},
		// Report-what-happens cases.
		{"read(2) with 0-byte buffer", func(t *testing.T, v *view.View) {
			fh, err := os.Open(vp(v, "src/a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			// os.File.Read skips the system call for empty buffers; call
			// read(2) directly.
			var buf [1]byte
			if _, err := syscall.Read(int(fh.Fd()), buf[:0]); err != nil {
				t.Fatal(err)
			}
		}, nil, none},
		{"open and close without reading", func(t *testing.T, v *view.View) {
			fh, err := os.Open(vp(v, "src/a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			fh.Close()
		}, nil, none},
		{"dd count=0", func(t *testing.T, v *view.View) { run(t, v.Dir, "dd", "if=src/a.txt", "of=/dev/null", "count=0") }, nil, none},
	})
}

func mmapByte(t *testing.T, path string, off int) {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	fi, _ := fh.Stat()
	b, err := syscall.Mmap(int(fh.Fd()), 0, int(fi.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	_ = b[off]
	if err := syscall.Munmap(b); err != nil {
		t.Fatal(err)
	}
}

// Expectations of the cases above that are recorded rather than designed:
// they pin down what this platform does.
func TestReadEdgeCasesOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("observations recorded on APFS")
	}
	f := newFixture(t)
	a := []string{"src/a.txt"}
	runScenarios(t, f, []scenario{
		{"read(2) with 0-byte buffer is not a read", func(t *testing.T, v *view.View) {
			fh, _ := os.Open(vp(v, "src/a.txt"))
			defer fh.Close()
			var buf [1]byte
			syscall.Read(int(fh.Fd()), buf[:0])
		}, none, none},
		{"open/close is not a read", func(t *testing.T, v *view.View) {
			fh, _ := os.Open(vp(v, "src/a.txt"))
			fh.Close()
		}, none, none},
		{"read at EOF is a read", func(t *testing.T, v *view.View) {
			fh, _ := os.Open(vp(v, "src/a.txt"))
			defer fh.Close()
			fh.ReadAt(make([]byte, 1), 1<<20)
		}, a, none},
	})
}

func TestNotReads(t *testing.T) {
	f := newFixture(t)
	runScenarios(t, f, []scenario{
		{"os.Stat", func(t *testing.T, v *view.View) {
			if _, err := os.Stat(vp(v, "src/a.txt")); err != nil {
				t.Fatal(err)
			}
		}, none, none},
		{"os.Lstat", func(t *testing.T, v *view.View) {
			if _, err := os.Lstat(vp(v, "src/a.txt")); err != nil {
				t.Fatal(err)
			}
		}, none, none},
		{"test -f", func(t *testing.T, v *view.View) { sh(t, v.Dir, "test -f src/a.txt") }, none, none},
		{"ls -l parent", func(t *testing.T, v *view.View) {
			if out := run(t, v.Dir, "ls", "-l", "src/sub"); !strings.Contains(out, "c.txt") {
				t.Fatalf("ls output %q", out)
			}
		}, none, []string{"src/sub"}},
		{"ls -l@e parent (xattrs, ACLs)", func(t *testing.T, v *view.View) {
			if runtime.GOOS != "darwin" {
				run(t, v.Dir, "ls", "-l", "src/sub")
				return
			}
			run(t, v.Dir, "ls", "-l@e", "src/sub")
		}, none, []string{"src/sub"}},
		{"append without reading", func(t *testing.T, v *view.View) {
			fh, err := os.OpenFile(vp(v, "src/a.txt"), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			fh.WriteString("more")
			fh.Close()
		}, nil, none},
		{"shell >> append", func(t *testing.T, v *view.View) { sh(t, v.Dir, "echo more >> src/a.txt") }, nil, none},
		// Content-derived facts available from metadata alone.
		{"wc -c (size only)", func(t *testing.T, v *view.View) { run(t, v.Dir, "wc", "-c", "src/a.txt") }, nil, none},
		{"test -s (size only)", func(t *testing.T, v *view.View) { sh(t, v.Dir, "test -s src/a.txt") }, nil, none},
	})
}

// On macOS the first execution of a new executable file lists the directory
// holding it (the system's code assessment, not the task). Every view file is
// a fresh clone, so executing a view file marks its directory listed. That
// over-reports a dependency (a cache miss when a sibling is added); it never
// hides one.
func TestFirstExecListsParent(t *testing.T) {
	f := newFixture(t)
	for _, prog := range []string{"script.sh", "tool"} {
		v := f.view(t)
		cmd := exec.Command(vp(v, "src/"+prog), "x")
		cmd.Dir = v.Dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", prog, err, out)
		}
		u := probe(t, v)
		t.Logf("first exec of src/%s: read=%q listed=%q", prog, f.fileReads(u), u.Listed)
		if !eq(f.fileReads(u), []string{"src/" + prog}) {
			t.Errorf("%s: read %q", prog, f.fileReads(u))
		}
		if len(u.Listed) > 1 || (len(u.Listed) == 1 && u.Listed[0] != "src") {
			t.Errorf("%s: listed %q, want at most the parent", prog, u.Listed)
		}
		if runtime.GOOS == "darwin" && !eq(u.Listed, []string{"src"}) {
			t.Logf("first exec did not list the parent this time (%q)", u.Listed)
		}
	}
}

// ---------------------------------------------------------------- listing

func TestListing(t *testing.T) {
	f := newFixture(t)
	runScenarios(t, f, []scenario{
		{"os.ReadDir", func(t *testing.T, v *view.View) {
			if _, err := os.ReadDir(vp(v, "src/sub")); err != nil {
				t.Fatal(err)
			}
		}, none, []string{"src/sub"}},
		{"os.ReadDir root", func(t *testing.T, v *view.View) {
			if _, err := os.ReadDir(v.Dir); err != nil {
				t.Fatal(err)
			}
		}, none, []string{""}},
		{"ls", func(t *testing.T, v *view.View) { run(t, v.Dir, "ls", "src/sub") }, none, []string{"src/sub"}},
		{"ls in cwd", func(t *testing.T, v *view.View) { run(t, vp(v, "src/sub"), "ls") }, none, []string{"src/sub"}},
		{"shell glob", func(t *testing.T, v *view.View) { sh(t, v.Dir, "echo src/sub/*.txt") }, none, []string{"src/sub"}},
		{"find", func(t *testing.T, v *view.View) { run(t, v.Dir, "find", ".", "-name", "x") }, none, f.scope.Dirs()},
		// Changing a directory's entries moves its ctime, which counts as
		// listing it: an over-report, accepted so that a listing followed
		// by stamping the access time back is seen.
		{"create file in dir", func(t *testing.T, v *view.View) {
			if err := os.WriteFile(vp(v, "src/sub/new.txt"), []byte("n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, none, []string{"src/sub"}},
		{"create dir in dir", func(t *testing.T, v *view.View) {
			if err := os.Mkdir(vp(v, "src/sub/newdir"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, none, []string{"src/sub"}},
		{"rename within dir", func(t *testing.T, v *view.View) {
			if err := os.Rename(vp(v, "src/b.txt"), vp(v, "src/b2.txt")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/b.txt"}, []string{"src"}},
	})
}

// ---------------------------------------------------------------- removal

// Removing an entry changes the directory that held it, which counts as
// listing that directory.
func TestRemoval(t *testing.T) {
	f := newFixture(t)
	runScenarios(t, f, []scenario{
		{"remove file", func(t *testing.T, v *view.View) {
			if err := os.Remove(vp(v, "src/a.txt")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/a.txt"}, []string{"src"}},
		{"rm -rf dir", func(t *testing.T, v *view.View) {
			if err := os.RemoveAll(vp(v, "src/sub")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/sub/c.txt", "src/sub/d.txt", "src/sub/deep/e.txt"}, []string{"src", "src/sub", "src/sub/deep"}},
		{"move dir out of view", func(t *testing.T, v *view.View) {
			if err := os.Rename(vp(v, "src/sub"), filepath.Join(t.TempDir(), "moved")); err != nil {
				t.Fatal(err)
			}
		}, []string{"src/sub/c.txt", "src/sub/d.txt", "src/sub/deep/e.txt"}, []string{"src", "src/sub", "src/sub/deep"}},
		{"replace file by dir", func(t *testing.T, v *view.View) {
			os.Remove(vp(v, "src/a.txt"))
			os.Mkdir(vp(v, "src/a.txt"), 0o755)
		}, []string{"src/a.txt"}, []string{"src"}},
		{"overwrite without reading", func(t *testing.T, v *view.View) {
			if err := os.WriteFile(vp(v, "src/a.txt"), []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, nil, none},
		{"shell > overwrite", func(t *testing.T, v *view.View) { sh(t, v.Dir, "echo new > src/a.txt") }, nil, none},
		{"truncate", func(t *testing.T, v *view.View) {
			if err := os.Truncate(vp(v, "src/a.txt"), 0); err != nil {
				t.Fatal(err)
			}
		}, nil, none},
	})
}

// --------------------------------------------------------------- timing

func TestReadTiming(t *testing.T) {
	f := newFixture(t)
	for _, delay := range []time.Duration{0, 2100 * time.Millisecond} {
		v := f.view(t)
		time.Sleep(delay)
		if _, err := os.ReadFile(vp(v, "src/b.txt")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadDir(vp(v, "src/sub")); err != nil {
			t.Fatal(err)
		}
		u := probe(t, v)
		if r := f.fileReads(u); !eq(r, []string{"src/b.txt"}) {
			t.Errorf("delay %v: read %q", delay, r)
		}
		if !eq(u.Listed, []string{"src/sub"}) {
			t.Errorf("delay %v: listed %q", delay, u.Listed)
		}
	}
}

// Old modification times are clamped, so a file last modified before the
// sentinel is still detected.
func TestReadOfAncientFile(t *testing.T) {
	isolateGit(t)
	root := resolvedTempDir(t)
	run(t, root, "git", "init", "-q")
	put(t, root, "old.txt", []byte("old"), 0o644)
	ancient := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	os.Chtimes(filepath.Join(root, "old.txt"), ancient, ancient)
	os.MkdirAll(filepath.Join(root, "d"), 0o755)
	put(t, root, "d/x", nil, 0o644)
	os.Chtimes(filepath.Join(root, "d"), ancient, ancient)
	snap, err := snapshot.FromWorktree(root, filepath.Join(t.TempDir(), "b"), nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := view.Materialize(snap.Scope(glob.MustCompile([]string{"**"})), filepath.Join(t.TempDir(), "v"))
	if err != nil {
		t.Fatal(err)
	}
	os.ReadFile(vp(v, "old.txt"))
	os.ReadDir(vp(v, "d"))
	u := probe(t, v)
	if !eq(u.Read, []string{"old.txt"}) || !eq(u.Listed, []string{"d"}) {
		t.Errorf("usage %+v", u)
	}
}

// ---------------------------------------------------------- independence

func TestViewsAreIndependent(t *testing.T) {
	f := newFixture(t)
	va := f.view(t)
	vb := f.view(t)
	if _, err := os.ReadFile(vp(va, "src/a.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(vp(va, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vp(va, "src/b.txt"), []byte("changed in A"), 0o644); err != nil {
		t.Fatal(err)
	}
	ua, ub := probe(t, va), probe(t, vb)
	// The write to src/b.txt moved its ctime, which counts as a read.
	if r := f.fileReads(ua); !eq(r, []string{"src/a.txt", "src/b.txt"}) {
		t.Errorf("view A read %q", r)
	}
	if r := f.fileReads(ub); len(r) != 0 || len(ub.Listed) != 0 {
		t.Errorf("view B affected: read %q listed %q", r, ub.Listed)
	}
	for _, p := range []string{"src/a.txt", "src/b.txt"} {
		fi, _ := os.Lstat(filepath.Join(f.snap.Dir, p))
		if fsx.WasAccessed(fi) {
			t.Errorf("base %s read", p)
		}
	}
	if got, _ := os.ReadFile(vp(vb, "src/b.txt")); string(got) != "bravo\n" {
		t.Errorf("write in A visible in B: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(f.snap.Dir, "src/b.txt")); string(got) != "bravo\n" {
		t.Errorf("write in A visible in base: %q", got)
	}
}

func TestConcurrentViews(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	views := make([]*view.View, 6)
	for i := range views {
		views[i] = f.view(t)
	}
	for i, v := range views {
		wg.Add(1)
		go func(i int, v *view.View) {
			defer wg.Done()
			if i%2 == 0 {
				os.ReadFile(vp(v, "src/a.txt"))
			}
		}(i, v)
	}
	wg.Wait()
	for i, v := range views {
		u := probe(t, v)
		want := []string{}
		if i%2 == 0 {
			want = []string{"src/a.txt"}
		}
		if r := f.fileReads(u); !eq(r, want) {
			t.Errorf("view %d read %q, want %q", i, r, want)
		}
	}
}

func TestTrackerWorks(t *testing.T) {
	if !view.TrackerWorks(t.TempDir()) {
		t.Fatal("TrackerWorks false on this file system")
	}
}

// ------------------------------------------------------------ known gaps

// A copy-on-write clone of a view file copies its content without reading
// it. On APFS neither the access time nor anything else of the source
// changes, so content that reaches a task this way goes unseen. This test
// records the gap; when it starts failing the gap has been closed.
//
// cp -c always asks for a clone. ditto makes one on some versions of macOS
// and reads the file on others; there the read is seen, as it should be.
func TestKnownGapCloneCopyIsUndetected(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("clonefile(2) is macOS")
	}
	f := newFixture(t)
	for _, c := range []struct {
		name    string
		cmd     []string
		file    string
		mayRead bool // the command may read the file instead of cloning it
	}{
		{"cp -c small", []string{"cp", "-c"}, "src/a.txt", false},
		{"cp -c big", []string{"cp", "-c"}, "src/big.bin", false},
		{"ditto small", []string{"ditto"}, "src/a.txt", true},
		{"ditto big", []string{"ditto"}, "src/big.bin", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := f.view(t)
			out := filepath.Join(t.TempDir(), "copy")
			args := append(append([]string{}, c.cmd[1:]...), vp(v, c.file), out)
			run(t, v.Dir, c.cmd[0], args...)
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := os.ReadFile(filepath.Join(f.root, c.file))
			if !bytes.Equal(got, want) {
				t.Fatal("copy differs")
			}
			u := probe(t, v)
			r := f.fileReads(u)
			t.Logf("KNOWN GAP check: %s of %s then reading the copy -> Probe reads %q", c.name, c.file, r)
			switch {
			case len(r) == 0:
			case c.mayRead && eq(r, []string{c.file}):
				t.Logf("%s read %s here instead of cloning it, and the read was seen", c.name, c.file)
			default:
				t.Errorf("gap closed? %s is now detected: %q", c.file, r)
			}
		})
	}
	// Plain cp (no clone) is detected, for both sizes.
	for _, file := range []string{"src/a.txt", "src/big.bin"} {
		v := f.view(t)
		run(t, v.Dir, "cp", vp(v, file), filepath.Join(t.TempDir(), "copy"))
		if r := f.fileReads(probe(t, v)); !eq(r, []string{file}) {
			t.Errorf("plain cp of %s: read %q", file, r)
		}
	}
}

// Only reading content counts. A task that depends on whether a file
// exists, or on its size or modification time, records no dependency.
func TestKnownGapMetadataOnlyDependency(t *testing.T) {
	f := newFixture(t)
	v := f.view(t)
	out := sh(t, v.Dir, `test -f src/a.txt && echo exists; wc -c < src/b.txt; stat -f %m src/sub/c.txt 2>/dev/null || stat -c %Y src/sub/c.txt`)
	u := probe(t, v)
	t.Logf("KNOWN GAP: task output depends on existence/size/mtime (%q) but Probe reports read=%q listed=%q", strings.Fields(out), f.fileReads(u), u.Listed)
	// wc -c with stdin redirected reads the file; existence and stat do not.
	if r := f.fileReads(u); len(r) > 1 {
		t.Errorf("unexpected reads %q", r)
	}
	// The view's modification times come from the work tree, not from the
	// snapshot ids.
	fi, _ := os.Lstat(vp(v, "src/sub/c.txt"))
	wfi, _ := os.Lstat(filepath.Join(f.root, "src/sub/c.txt"))
	t.Logf("view mtime %v, work-tree mtime %v", fi.ModTime(), wfi.ModTime())
}

// Extended attributes travel from the work tree into the base directory and
// the view with the clone, but are not part of any id.
func TestExtendedAttributesTravel(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("xattr tool is macOS")
	}
	isolateGit(t)
	root := resolvedTempDir(t)
	run(t, root, "git", "init", "-q")
	put(t, root, "a", []byte("a"), 0o644)
	run(t, root, "xattr", "-w", "user.dejamo", "hidden-value", filepath.Join(root, "a"))
	snap, err := snapshot.FromWorktree(root, filepath.Join(t.TempDir(), "b"), nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := view.Materialize(snap.Scope(glob.MustCompile([]string{"a"})), filepath.Join(t.TempDir(), "v"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("xattr", "-p", "user.dejamo", vp(v, "a"))
	got, _ := cmd.Output()
	u := probe(t, v)
	t.Logf("xattr in view: %q; Probe read=%q", strings.TrimSpace(string(got)), u.Read)
}

// --------------------------------------------------------------- mirrors

type mirrorFixture struct {
	real string
	v    *view.View
	snap *snapshot.Snapshot
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	isolateGit(t)
	real := filepath.Join(resolvedTempDir(t), "repo")
	os.MkdirAll(real, 0o755)
	run(t, real, "git", "init", "-q")
	put(t, real, ".gitignore", []byte("node_modules\n"), 0o644)
	put(t, real, "package.json", []byte("{}"), 0o644)
	put(t, real, "packages/ws/package.json", []byte(`{"name":"ws"}`), 0o644)
	put(t, real, "packages/ws/index.js", []byte("ws"), 0o644)
	put(t, real, "packages/y/package.json", []byte(`{"name":"y"}`), 0o644)
	put(t, real, "scripts/tool.js", []byte("not in scope"), 0o644)

	nm := "node_modules/"
	put(t, real, nm+"real/index.js", []byte("real"), 0o644)
	put(t, real, nm+".pnpm/x@1.0.0/node_modules/x/index.js", []byte("x"), 0o644)
	put(t, real, nm+".pnpm/x@1.0.0/node_modules/x/bin/tool.js", []byte("#!/bin/sh\necho tool\n"), 0o755)
	link(t, real, ".pnpm/x@1.0.0/node_modules/x", nm+"x")
	link(t, real, "../packages/ws", nm+"ws")
	link(t, real, "../../packages/y", nm+"@s/y")
	put(t, real, nm+"@s/z/index.js", []byte("z"), 0o644)
	link(t, real, "../x/bin/tool.js", nm+".bin/tool")
	put(t, real, nm+".bin/shim", []byte("#!/bin/sh\necho shim\n"), 0o755)
	link(t, real, "../scripts", nm+"outofscope")
	// Nested mount inside a workspace package.
	link(t, real, "../../y", "packages/ws/node_modules/y")
	put(t, real, "packages/ws/node_modules/dep/index.js", []byte("dep"), 0o644)

	snap, err := snapshot.FromWorktree(real, filepath.Join(t.TempDir(), "base"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Paths() {
		if strings.Contains(p, "node_modules") {
			t.Fatalf("node_modules in snapshot: %s", p)
		}
	}
	v, err := view.Materialize(snap.Scope(glob.MustCompile([]string{"package.json", "packages"})), filepath.Join(resolvedTempDir(t), "view"))
	if err != nil {
		t.Fatal(err)
	}
	return &mirrorFixture{real: real, v: v, snap: snap}
}

func resolve(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("resolve %s: %v", p, err)
	}
	return r
}

func TestMirrorMount(t *testing.T) {
	m := newMirrorFixture(t)
	mounts := map[string]bool{"node_modules": true}
	if err := view.MirrorMount(m.real, m.v.Dir, "node_modules", mounts); err != nil {
		t.Fatal(err)
	}
	if err := view.MirrorMount(m.real, m.v.Dir, "packages/ws/node_modules", mounts); err != nil {
		t.Fatal(err)
	}
	u := probe(t, m.v)
	if len(u.Read) != 0 {
		t.Errorf("mounting read view files: %q", u.Read)
	}
	t.Logf("listed after mounting: %q", u.Listed)

	viewNM := filepath.Join(m.v.Dir, "node_modules")
	realNM := filepath.Join(m.real, "node_modules")
	inView := func(rel, want string) {
		t.Helper()
		if got := resolve(t, filepath.Join(m.v.Dir, rel)); got != resolve(t, filepath.Join(m.v.Dir, want)) {
			t.Errorf("%s resolves to %s, want view's %s", rel, got, want)
		}
	}
	inReal := func(rel, want string) {
		t.Helper()
		if got := resolve(t, filepath.Join(m.v.Dir, rel)); got != filepath.Join(m.real, want) {
			t.Errorf("%s resolves to %s, want real %s", rel, got, want)
		}
	}
	inView("node_modules/ws", "packages/ws")
	inView("node_modules/@s/y", "packages/y")
	inView("packages/ws/node_modules/y", "packages/y")
	inReal("node_modules/real", "node_modules/real")
	inReal("node_modules/x", "node_modules/.pnpm/x@1.0.0/node_modules/x")
	inReal("node_modules/@s/z", "node_modules/@s/z")
	inReal("node_modules/.bin/tool", "node_modules/.pnpm/x@1.0.0/node_modules/x/bin/tool.js")
	inReal("packages/ws/node_modules/dep", "packages/ws/node_modules/dep")

	// The scoped directories and .bin are real directories in the view.
	for _, d := range []string{"@s", ".bin"} {
		fi, err := os.Lstat(filepath.Join(viewNM, d))
		if err != nil || !fi.IsDir() {
			t.Errorf("%s is not a directory in the mirror: %v", d, err)
		}
	}
	if out := run(t, m.v.Dir, filepath.Join(viewNM, ".bin", "shim")); strings.TrimSpace(out) != "shim" {
		t.Errorf("shim output %q", out)
	}
	if out := run(t, m.v.Dir, filepath.Join(viewNM, ".bin", "tool")); strings.TrimSpace(out) != "tool" {
		t.Errorf("tool output %q", out)
	}
	// A link into the repository outside the scope is re-aimed at the view
	// and so does not resolve: it can never reach the live work tree.
	if _, err := os.Stat(filepath.Join(viewNM, "outofscope")); err == nil {
		t.Errorf("out-of-scope repository link resolves")
	}

	// Reading third-party code through the mirror reads no view file.
	for _, rel := range []string{"real/index.js", "x/index.js", "@s/z/index.js", ".bin/tool"} {
		if _, err := os.ReadFile(filepath.Join(viewNM, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.ReadDir(filepath.Join(viewNM, "x")); err != nil {
		t.Fatal(err)
	}
	if u := probe(t, m.v); len(u.Read) != 0 {
		t.Errorf("reading node_modules marked view files read: %q", u.Read)
	}
	// Reading a workspace package through the mirror is a read of the view.
	os.ReadFile(filepath.Join(viewNM, "ws", "package.json"))
	os.ReadFile(filepath.Join(viewNM, "@s", "y", "package.json"))
	if u := probe(t, m.v); !eq(u.Read, []string{"packages/ws/package.json", "packages/y/package.json"}) {
		t.Errorf("workspace reads through the mirror: %q", u.Read)
	}
	// The real node_modules is untouched.
	if fi, err := os.Lstat(filepath.Join(realNM, "ws")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("real node_modules/ws changed")
	}
}

func TestMirrorMountMissing(t *testing.T) {
	m := newMirrorFixture(t)
	if err := view.MirrorMount(m.real, m.v.Dir, "no/such/node_modules", map[string]bool{"node_modules": true}); err != nil {
		t.Fatalf("missing mount: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.v.Dir, "no")); err == nil {
		t.Error("missing mount created a directory")
	}
}

// A package directory that is mirrored as a whole is the real directory, so
// a relative symlink inside it that points back into the repository resolves
// against the real repository: the live work tree, not the frozen view.
func TestKnownGapLinkInsideMirroredPackage(t *testing.T) {
	m := newMirrorFixture(t)
	link(t, m.real, "../../packages/ws/index.js", "node_modules/real/ws-index.js")
	if err := view.MirrorMount(m.real, m.v.Dir, "node_modules", map[string]bool{"node_modules": true}); err != nil {
		t.Fatal(err)
	}
	put(t, m.real, "packages/ws/index.js", []byte("LIVE EDIT"), 0o644) // after the snapshot
	got, err := os.ReadFile(filepath.Join(m.v.Dir, "node_modules", "real", "ws-index.js"))
	if err != nil {
		t.Fatal(err)
	}
	u := probe(t, m.v)
	t.Logf("KNOWN GAP check: read through node_modules/real/ws-index.js gave %q; Probe reads %q", got, u.Read)
	if string(got) == "LIVE EDIT" && len(u.Read) == 0 {
		t.Log("KNOWN GAP: content of the live work tree reached the task and no read was recorded")
	}
}

// Sanity: io.Copy through a pipe is a read like any other.
func TestReadViaPipe(t *testing.T) {
	f := newFixture(t)
	v := f.view(t)
	cmd := exec.Command("sh", "-c", "cat < src/b.txt")
	cmd.Dir = v.Dir
	stdout, _ := cmd.StdoutPipe()
	cmd.Start()
	io.Copy(io.Discard, stdout)
	cmd.Wait()
	r := f.fileReads(probe(t, v))
	sort.Strings(r)
	if !eq(r, []string{"src/b.txt"}) {
		t.Errorf("read %q", r)
	}
}
