package record

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
)

func baseKeyInput() KeyInput {
	return KeyInput{
		V:         SchemaVersion,
		Task:      "test",
		Run:       "go test ./...",
		Cwd:       ".",
		Files:     []string{"a.go"},
		Scope:     []string{"**"},
		Mounts:    []string{"node_modules"},
		Existence: "abc",
		Home:      "/home/x",
		Network:   false,
		Env:       [][2]string{{"GOFLAGS", "h1"}},
		Always:    [][3]string{{"go.mod", "100644", "id1"}},
		Toolchain: [][2]string{{"go version", "t1"}},
		Platform:  "linux/amd64",
	}
}

func TestKeyDeterministic(t *testing.T) {
	a, b := baseKeyInput(), baseKeyInput()
	if a.Key() != b.Key() {
		t.Fatal("identical inputs gave different keys")
	}
	if len(a.Key()) != 64 {
		t.Fatalf("key length %d", len(a.Key()))
	}
}

func TestKeyEveryFieldMatters(t *testing.T) {
	base := baseKeyInput().Key()
	cases := map[string]func(k *KeyInput){
		"Task":      func(k *KeyInput) { k.Task = "lint" },
		"Run":       func(k *KeyInput) { k.Run = "go vet ./..." },
		"Cwd":       func(k *KeyInput) { k.Cwd = "sub" },
		"Files":     func(k *KeyInput) { k.Files = []string{"b.go"} },
		"FilesNil":  func(k *KeyInput) { k.Files = nil },
		"Scope":     func(k *KeyInput) { k.Scope = []string{"src"} },
		"Mounts":    func(k *KeyInput) { k.Mounts = []string{"vendor"} },
		"Existence": func(k *KeyInput) { k.Existence = "abd" },
		"Home":      func(k *KeyInput) { k.Home = "/home/y" },
		"Network":   func(k *KeyInput) { k.Network = true },
		"EnvValue":  func(k *KeyInput) { k.Env = [][2]string{{"GOFLAGS", "h2"}} },
		"EnvName":   func(k *KeyInput) { k.Env = [][2]string{{"GOARCH", "h1"}} },
		"EnvExtra":  func(k *KeyInput) { k.Env = append(k.Env, [2]string{"X", "-"}) },
		"Always":    func(k *KeyInput) { k.Always = [][3]string{{"go.mod", "100644", "id2"}} },
		"AlwaysMode": func(k *KeyInput) {
			k.Always = [][3]string{{"go.mod", "100755", "id1"}}
		},
		"Toolchain": func(k *KeyInput) { k.Toolchain = [][2]string{{"go version", "t2"}} },
		"Platform":  func(k *KeyInput) { k.Platform = "any" },
		"V":         func(k *KeyInput) { k.V = SchemaVersion + 1 },
		// Field boundaries must not be ambiguous.
		"RunCwdShift": func(k *KeyInput) { k.Run = "go test ./..." + "."; k.Cwd = "" },
	}
	seen := map[string]string{base: "base"}
	for name, mut := range cases {
		k := baseKeyInput()
		mut(&k)
		got := k.Key()
		if got == base {
			t.Errorf("%s: key did not change", name)
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("%s: same key as %s", name, prev)
		}
		seen[got] = name
	}
}

func TestManifestNormalizeDigest(t *testing.T) {
	a := Manifest{
		Tracker: "atime",
		Files:   [][3]string{{"b", "100644", "2"}, {"a", "100644", "1"}, {"c/d", "100755", "3"}},
		Dirs:    [][2]string{{"c", "h2"}, {".", "h1"}},
	}
	b := Manifest{
		Tracker: "atime",
		Files:   [][3]string{{"c/d", "100755", "3"}, {"a", "100644", "1"}, {"b", "100644", "2"}},
		Dirs:    [][2]string{{".", "h1"}, {"c", "h2"}},
	}
	a.Normalize()
	b.Normalize()
	if a.Digest() != b.Digest() {
		t.Fatal("order changed the digest after Normalize")
	}

	n := Manifest{Tracker: "none"}
	e := Manifest{Tracker: "none", Files: [][3]string{}, Dirs: [][2]string{}}
	n.Normalize()
	e.Normalize()
	if n.Digest() != e.Digest() {
		t.Fatal("nil and empty slices digest differently after Normalize")
	}

	c := a
	c.Files = append([][3]string(nil), a.Files...)
	c.Files[0][2] = "x"
	if c.Digest() == a.Digest() {
		t.Fatal("changing a file id did not change the digest")
	}
	d := a
	d.Tracker = "none"
	if d.Digest() == a.Digest() {
		t.Fatal("changing the tracker did not change the digest")
	}
}

// --- Manifest.Check against real snapshots ---

type repo struct {
	t    *testing.T
	root string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	// Isolate from the developer's git configuration.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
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
	t.Setenv("HOME", t.TempDir())
	r := &repo{t: t, root: t.TempDir()}
	r.git("init", "-q")
	return r
}

func (r *repo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.root
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (r *repo) write(p, content string, mode os.FileMode) {
	r.t.Helper()
	full := filepath.Join(r.root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) remove(p string) {
	r.t.Helper()
	if err := os.RemoveAll(filepath.Join(r.root, p)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) commit() *snapshot.Snapshot {
	r.t.Helper()
	r.git("add", "-A")
	r.git("-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"commit", "-q", "--allow-empty", "-m", "x")
	s, err := snapshot.FromTree(r.root, "HEAD", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func scopeAll(s *snapshot.Snapshot) *snapshot.Scoped {
	return s.Scope(glob.MustCompile([]string{"**"}))
}

// manifestFor records files and dirs as they are in sc.
func manifestFor(t *testing.T, sc *snapshot.Scoped, files, dirs []string) Manifest {
	t.Helper()
	m := Manifest{Tracker: "atime"}
	for _, f := range files {
		e, ok := sc.Snap.Get(f)
		if !ok {
			t.Fatalf("%s not in snapshot", f)
		}
		m.Files = append(m.Files, [3]string{f, e.ModeString(), e.ID})
	}
	for _, d := range dirs {
		key := d
		if d == "." {
			key = ""
		}
		h, ok := sc.ListingHash(key)
		if !ok {
			t.Fatalf("dir %s not in scope", d)
		}
		m.Dirs = append(m.Dirs, [2]string{d, h})
	}
	m.Normalize()
	return m
}

func TestManifestCheck(t *testing.T) {
	type tc struct {
		name   string
		change func(r *repo)
		scope  []string // nil means **
		dirs   []string // nil means ".", "src", "lib"
		want   string   // "" means match
		path   string
	}
	cases := []tc{
		{name: "unchanged", change: func(r *repo) {}},
		{name: "content changed", change: func(r *repo) { r.write("src/a.go", "package a // v2\n", 0o644) }, want: "changed", path: "src/a.go"},
		{name: "file removed", change: func(r *repo) { r.remove("src/a.go") }, want: "removed", path: "src/a.go"},
		{name: "exec bit flipped", change: func(r *repo) { r.write("run.sh", "#!/bin/sh\n", 0o755) }, want: "mode changed", path: "run.sh"},
		{name: "sibling added in listed dir", change: func(r *repo) { r.write("src/new.go", "package a\n", 0o644) }, want: "entries changed", path: "src/"},
		{name: "file added at listed root", change: func(r *repo) { r.write("NEW", "x\n", 0o644) }, want: "entries changed", path: "./"},
		{name: "file added in unlisted dir", change: func(r *repo) { r.write("docs/more.md", "y\n", 0o644) }},
		{name: "directory removed", change: func(r *repo) {
			// Remove only lib/, which the manifest lists as a directory but
			// whose files it did not read.
			r.remove("lib")
		}, dirs: []string{"lib", "src"}, want: "directory removed", path: "lib/"},
		{name: "excluded by narrower scope", change: func(r *repo) {}, scope: []string{"src"}, want: "removed", path: "README"},
		{name: "unread file changed", change: func(r *repo) { r.write("docs/guide.md", "changed\n", 0o644) }},
		{name: "unread file in listed dir changed", change: func(r *repo) { r.write("src/b.go", "package a // v2\n", 0o644) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRepo(t)
			r.write("README", "hello\n", 0o644)
			r.write("run.sh", "#!/bin/sh\n", 0o644)
			r.write("src/a.go", "package a\n", 0o644)
			r.write("src/b.go", "package a\n", 0o644)
			r.write("lib/x.go", "package lib\n", 0o644)
			r.write("docs/guide.md", "guide\n", 0o644)
			first := scopeAll(r.commit())
			dirs := c.dirs
			if dirs == nil {
				dirs = []string{".", "src", "lib"}
			}
			m := manifestFor(t, first, []string{"README", "run.sh", "src/a.go"}, dirs)
			if mm := m.Check(first); mm != nil {
				t.Fatalf("manifest does not match its own snapshot: %v", mm)
			}

			c.change(r)
			snap := r.commit()
			sc := scopeAll(snap)
			if c.scope != nil {
				sc = snap.Scope(glob.MustCompile(c.scope))
			}
			mm := m.Check(sc)
			if c.want == "" {
				if mm != nil {
					t.Fatalf("want match, got %v", mm)
				}
				return
			}
			if mm == nil {
				t.Fatalf("want %q, got match", c.want)
			}
			if mm.Reason != c.want || mm.Path != c.path {
				t.Fatalf("got %q %q, want %q %q", mm.Path, mm.Reason, c.path, c.want)
			}
		})
	}
}

// A file replaced by a symlink with the same target bytes must not match:
// the blob id is the same but the mode is not.
func TestManifestCheckSymlinkSwap(t *testing.T) {
	r := newRepo(t)
	r.write("link", "target", 0o644)
	r.write("target", "x\n", 0o644)
	first := scopeAll(r.commit())
	m := manifestFor(t, first, []string{"link"}, nil)
	r.remove("link")
	if err := os.Symlink("target", filepath.Join(r.root, "link")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	mm := m.Check(scopeAll(r.commit()))
	if mm == nil || mm.Reason != "mode changed" {
		t.Fatalf("got %v, want mode changed", mm)
	}
}

// --- Record identity and digest ---

func baseRecord() *Record {
	m := Manifest{
		Tracker: "atime",
		Files:   [][3]string{{"a", "100644", "id-a"}, {"b", "100755", "id-b"}},
		Dirs:    [][2]string{{".", "h-root"}},
	}
	m.Normalize()
	return &Record{
		V:        SchemaVersion,
		Task:     "test",
		L1:       strings.Repeat("a", 64),
		Manifest: m,
		Result:   Result{Exit: 0, DurationMs: 12},
		Executor: Executor{Isolation: "ns", Platform: "linux/amd64", Version: "1"},
		Origin:   Origin{Stage: "main", Time: "2026-01-01T00:00:00Z", Commit: "c", Run: "r", Actor: "u"},
		Sig:      &Sig{Alg: "ed25519", KeyID: "k", Sig: "s"},
	}
}

// clone deep-copies a record so mutations do not leak into the base.
func clone(t *testing.T, r *Record) *Record {
	t.Helper()
	var c Record
	if err := json.Unmarshal(r.Encode(), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestRecordID(t *testing.T) {
	base := baseRecord()
	id := base.ID()
	same := map[string]func(r *Record){
		"Result":   func(r *Record) { r.Result.Exit = 1; r.Result.DurationMs = 99 },
		"Origin":   func(r *Record) { r.Origin.Stage = "pr"; r.Origin.Actor = "v" },
		"Executor": func(r *Record) { r.Executor.Isolation = "view" },
		"Sig":      func(r *Record) { r.Sig = &Sig{Alg: "github-oidc", JWT: "x"} },
		"NoSig":    func(r *Record) { r.Sig = nil },
	}
	for name, mut := range same {
		r := clone(t, base)
		mut(r)
		if r.ID() != id {
			t.Errorf("%s changed the ID", name)
		}
	}
	diff := map[string]func(r *Record){
		"L1":       func(r *Record) { r.L1 = strings.Repeat("b", 64) },
		"FileID":   func(r *Record) { r.Manifest.Files[0][2] = "other" },
		"FileMode": func(r *Record) { r.Manifest.Files[0][1] = "100755" },
		"FilePath": func(r *Record) { r.Manifest.Files[0][0] = "z" },
		"Dir":      func(r *Record) { r.Manifest.Dirs[0][1] = "other" },
		"AddFile":  func(r *Record) { r.Manifest.Files = append(r.Manifest.Files, [3]string{"c", "100644", "x"}) },
		"Tracker":  func(r *Record) { r.Manifest.Tracker = "none" },
	}
	for name, mut := range diff {
		r := clone(t, base)
		mut(r)
		if r.ID() == id {
			t.Errorf("%s did not change the ID", name)
		}
	}
}

func TestRecordBodyDigest(t *testing.T) {
	base := baseRecord()
	d := base.BodyDigest()
	for _, sig := range []*Sig{nil, {Alg: "github-oidc", JWT: "x"}, {Alg: "ed25519", KeyID: "other", Sig: "zz"}} {
		r := clone(t, base)
		r.Sig = sig
		if r.BodyDigest() != d {
			t.Errorf("Sig %+v changed the body digest", sig)
		}
	}
	if base.Sig == nil || base.Sig.KeyID != "k" {
		t.Fatal("BodyDigest modified the record's Sig")
	}
	muts := map[string]func(r *Record){
		"V":                  func(r *Record) { r.V++ },
		"Task":               func(r *Record) { r.Task = "lint" },
		"L1":                 func(r *Record) { r.L1 = strings.Repeat("b", 64) },
		"Manifest.Tracker":   func(r *Record) { r.Manifest.Tracker = "none" },
		"Manifest.FileID":    func(r *Record) { r.Manifest.Files[1][2] = "zz" },
		"Manifest.FileMode":  func(r *Record) { r.Manifest.Files[1][1] = "100644" },
		"Manifest.Dir":       func(r *Record) { r.Manifest.Dirs[0][1] = "zz" },
		"Result.Exit":        func(r *Record) { r.Result.Exit = 1 },
		"Result.DurationMs":  func(r *Record) { r.Result.DurationMs = 13 },
		"Executor.Isolation": func(r *Record) { r.Executor.Isolation = "view" },
		"Executor.Platform":  func(r *Record) { r.Executor.Platform = "darwin/arm64" },
		"Executor.Version":   func(r *Record) { r.Executor.Version = "2" },
		"Origin.Stage":       func(r *Record) { r.Origin.Stage = "pr" },
		"Origin.Time":        func(r *Record) { r.Origin.Time = "2026-01-02T00:00:00Z" },
		"Origin.Commit":      func(r *Record) { r.Origin.Commit = "d" },
		"Origin.Run":         func(r *Record) { r.Origin.Run = "s" },
		"Origin.Actor":       func(r *Record) { r.Origin.Actor = "v" },
	}
	for name, mut := range muts {
		r := clone(t, base)
		mut(r)
		if r.BodyDigest() == d {
			t.Errorf("%s did not change the body digest", name)
		}
	}
}

func TestEncodeDecode(t *testing.T) {
	r := baseRecord()
	got, err := Decode(r.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Encode()) != string(r.Encode()) {
		t.Fatalf("round trip changed the record:\n%s\n%s", r.Encode(), got.Encode())
	}
	if got.BodyDigest() != r.BodyDigest() || got.ID() != r.ID() {
		t.Fatal("round trip changed digest or id")
	}

	// A record with nil manifest slices must keep its digest across a round trip.
	r2 := baseRecord()
	r2.Manifest.Files, r2.Manifest.Dirs = nil, nil
	got2, err := Decode(r2.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if got2.BodyDigest() != r2.BodyDigest() {
		t.Fatal("round trip of a record with nil slices changed its digest")
	}

	bad := map[string]func() []byte{
		"schema":  func() []byte { x := baseRecord(); x.V = SchemaVersion + 1; return x.Encode() },
		"schema0": func() []byte { x := baseRecord(); x.V = 0; return x.Encode() },
		"json":    func() []byte { return []byte(`{"v":1,`) },
		"notjson": func() []byte { return []byte(`hello`) },
		"short":   func() []byte { x := baseRecord(); x.L1 = strings.Repeat("a", 63); return x.Encode() },
		"long":    func() []byte { x := baseRecord(); x.L1 = strings.Repeat("a", 65); return x.Encode() },
		"empty":   func() []byte { x := baseRecord(); x.L1 = ""; return x.Encode() },
	}
	for name, data := range bad {
		if _, err := Decode(data()); err == nil {
			t.Errorf("%s: Decode accepted it", name)
		}
	}
}
