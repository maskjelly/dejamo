package record

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/glob"
)

// The helpers newRepo, scopeAll, manifestFor and clone come from
// record_test.go, which is in this package.

func nameRecord(when time.Time) *Record {
	m := Manifest{
		Tracker: "atime",
		Files:   [][3]string{{"a", "100644", "id-a"}, {"src/b", "100755", "id-b"}},
		Dirs:    [][2]string{{".", "h-root"}, {"src", "h-src"}},
	}
	m.Normalize()
	return &Record{
		V:        SchemaVersion,
		Task:     "test",
		L1:       strings.Repeat("c", 64),
		Manifest: m,
		Origin:   Origin{Stage: "main", Time: when.UTC().Format(time.RFC3339)},
		Sig:      &Sig{Alg: "ed25519", KeyID: "aaaa", Sig: "s"},
	}
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func TestNameLayoutRoundTripsThroughParseName(t *testing.T) {
	when := time.Date(2026, 5, 17, 12, 34, 56, 0, time.UTC)
	rec := nameRecord(when)
	name := rec.Name()
	if len(name) != 67 {
		t.Fatalf("len(Name()) = %d, want 67: %q", len(name), name)
	}
	if name[0] != 'r' || !isLowerHex(name[1:]) {
		t.Fatalf("name %q is not r + lower-case hex", name)
	}
	n, ok := ParseName(name)
	if !ok {
		t.Fatalf("ParseName(%q) rejected its own name", name)
	}
	if n.Name != name {
		t.Errorf("Name = %q, want %q", n.Name, name)
	}
	if want := rec.Manifest.Shape().Tag(); n.Shape != want {
		t.Errorf("Shape = %q, want %q", n.Shape, want)
	}
	if want := rec.ID()[:32]; n.Claim != want {
		t.Errorf("Claim = %q, want %q", n.Claim, want)
	}
	if !n.When.Equal(when) {
		t.Errorf("When = %v, want %v", n.When, when)
	}
}

func TestParseNameRejectsMalformedNames(t *testing.T) {
	good := nameRecord(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).Name()
	if _, ok := ParseName(good); !ok {
		t.Fatalf("good name %q rejected", good)
	}
	set := func(i int, c byte) string {
		b := []byte(good)
		b[i] = c
		return string(b)
	}
	// Offsets of one character inside each field.
	fields := map[string]int{"shape": 1, "claim": 1 + 16, "time": 1 + 16 + 32, "signer": 1 + 16 + 32 + 10}
	bad := map[string]string{
		"empty":       "",
		"66 chars":    good[:66],
		"68 chars":    good + "0",
		"first R":     "R" + good[1:],
		"first s":     "s" + good[1:],
		"upper hex":   set(5, 'A'),
		"old-style":   strings.Repeat("ab", 32),
		"r+old-style": "r" + strings.Repeat("ab", 32),
	}
	for f, i := range fields {
		bad["non-hex in "+f] = set(i, 'g')
		bad["upper in "+f] = set(i, 'F')
	}
	for label, s := range bad {
		if n, ok := ParseName(s); ok {
			t.Errorf("%s: ParseName(%q) accepted it: %+v", label, s, n)
		}
	}
}

func TestNameDiffersBySignerButKeepsShapeAndClaim(t *testing.T) {
	when := time.Date(2026, 3, 3, 3, 3, 3, 0, time.UTC)
	dev := nameRecord(when)
	ci := clone(t, dev)
	ci.Sig = &Sig{Alg: "github-oidc", JWT: "jwt"}
	unsigned := clone(t, dev)
	unsigned.Sig = nil

	names := map[string]string{"dev": dev.Name(), "ci": ci.Name(), "unsigned": unsigned.Name()}
	seen := map[string]string{}
	for who, name := range names {
		if other, dup := seen[name]; dup {
			t.Errorf("%s and %s share the name %s", who, other, name)
		}
		seen[name] = who
		n, ok := ParseName(name)
		if !ok {
			t.Fatalf("%s: name %q not accepted", who, name)
		}
		if n.Shape != dev.Manifest.Shape().Tag() || n.Claim != dev.ID()[:32] {
			t.Errorf("%s: shape/claim %s/%s differ from %s/%s", who, n.Shape, n.Claim, dev.Manifest.Shape().Tag(), dev.ID()[:32])
		}
	}
	// Only the signer part differs.
	if names["dev"][:59] != names["ci"][:59] {
		t.Errorf("names differ before the signer field: %s vs %s", names["dev"], names["ci"])
	}
	// The key id matters too, not only the algorithm.
	other := clone(t, dev)
	other.Sig.KeyID = "bbbb"
	if other.Name() == dev.Name() {
		t.Error("two ed25519 keys gave the same name")
	}
}

func TestShapeTagIgnoresContentButNotPathsOrTracker(t *testing.T) {
	base := nameRecord(time.Unix(1_800_000_000, 0))
	tag := base.Manifest.Shape().Tag()
	if len(tag) != 16 || !isLowerHex(tag) {
		t.Fatalf("tag %q is not 16 lower-case hex", tag)
	}

	content := clone(t, base)
	content.Manifest.Files[0][2] = "other-id"
	content.Manifest.Dirs[0][1] = "other-listing"
	if got := content.Manifest.Shape().Tag(); got != tag {
		t.Errorf("changing file ids changed the shape tag: %s vs %s", got, tag)
	}
	if content.ID()[:32] == base.ID()[:32] {
		t.Error("changing file ids did not change the claim")
	}

	paths := clone(t, base)
	paths.Manifest.Files = append(paths.Manifest.Files, [3]string{"z", "100644", "id-z"})
	paths.Manifest.Normalize()
	if paths.Manifest.Shape().Tag() == tag {
		t.Error("another set of files kept the shape tag")
	}
	dirs := clone(t, base)
	dirs.Manifest.Dirs = dirs.Manifest.Dirs[:1]
	if dirs.Manifest.Shape().Tag() == tag {
		t.Error("another set of dirs kept the shape tag")
	}
	// A path moved from Files to Dirs is a different shape.
	moved := Shape{Tracker: "atime", Files: []string{"a"}, Dirs: []string{"b"}}
	moved2 := Shape{Tracker: "atime", Files: []string{"b"}, Dirs: []string{"a"}}
	if moved.Tag() == moved2.Tag() {
		t.Error("swapping files and dirs kept the shape tag")
	}

	tracker := clone(t, base)
	tracker.Manifest.Tracker = "none"
	if tracker.Manifest.Shape().Tag() == tag {
		t.Error("another tracker kept the shape tag")
	}
}

func TestClaimOfMatchesRecordIDIncludingPack(t *testing.T) {
	rec := nameRecord(time.Unix(1_800_000_000, 0))
	if got, want := ClaimOf(rec.L1, rec.Manifest, nil), rec.ID()[:32]; got != want {
		t.Fatalf("ClaimOf without pack = %s, want %s", got, want)
	}
	packed := clone(t, rec)
	packed.Pack = &Pack{SHA256: strings.Repeat("d", 64), Size: 10, Format: "tar.zst"}
	withPack := ClaimOf(rec.L1, rec.Manifest, packed.Pack)
	if withPack != packed.ID()[:32] {
		t.Fatalf("ClaimOf with pack = %s, want %s", withPack, packed.ID()[:32])
	}
	if withPack == rec.ID()[:32] {
		t.Fatal("pack did not change the claim")
	}
	if n, _ := ParseName(packed.Name()); n.Claim != withPack {
		t.Fatalf("packed name claim %s, want %s", n.Claim, withPack)
	}
	other := &Pack{SHA256: strings.Repeat("e", 64), Size: 10, Format: "tar.zst"}
	if ClaimOf(rec.L1, rec.Manifest, other) == withPack {
		t.Fatal("two pack digests gave the same claim")
	}
}

func TestNameClampsUnusableTimesToEpoch(t *testing.T) {
	cases := map[string]struct {
		time string
		want int64
	}{
		"empty":       {"", 0},
		"unparsable":  {"yesterday", 0},
		"not RFC3339": {"2026-01-01 00:00:00", 0},
		"before 1970": {"1969-12-31T23:59:59Z", 0},
		"year 1":      {"0001-01-01T00:00:00Z", 0},
		"epoch":       {"1970-01-01T00:00:00Z", 0},
		"year 9999":   {"9999-12-31T23:59:59Z", 253402300799},
		"with offset": {"2026-01-01T02:00:00+02:00", 1767225600},
	}
	for label, c := range cases {
		rec := nameRecord(time.Unix(0, 0))
		rec.Origin.Time = c.time
		name := rec.Name()
		if len(name) != 67 {
			t.Errorf("%s: len %d", label, len(name))
			continue
		}
		n, ok := ParseName(name)
		if !ok {
			t.Errorf("%s: ParseName rejected %q", label, name)
			continue
		}
		if got := n.When.Unix(); got != c.want {
			t.Errorf("%s: When = %d, want %d", label, got, c.want)
		}
	}
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	keep := 30 * 24 * time.Hour
	at := func(d time.Duration) string { return nameRecord(now.Add(d)).Name() }
	cases := []struct {
		label string
		name  string
		want  bool
	}{
		{"a minute ago", at(-time.Minute), false},
		{"just inside keep", at(-keep + time.Minute), false},
		{"older than keep", at(-keep - time.Hour), true},
		{"23h in the future", at(23 * time.Hour), false},
		{"24h1m in the future", at(24*time.Hour + time.Minute), true},
		{"a year in the future", at(365 * 24 * time.Hour), true},
		{"empty", "", true},
		{"old-style id", strings.Repeat("ab", 32), true},
		{"upper case", strings.ToUpper(at(-time.Minute)), true},
		{"truncated", at(-time.Minute)[:66], true},
	}
	for _, c := range cases {
		if got := Expired(c.name, now, keep); got != c.want {
			t.Errorf("%s: Expired(%q) = %v, want %v", c.label, c.name, got, c.want)
		}
	}
	// An unusable time is clamped to 1970 and so is expired.
	r := nameRecord(now)
	r.Origin.Time = ""
	if !Expired(r.Name(), now, keep) {
		t.Error("record with no time is not expired")
	}
}

func TestShapeFillAgainstSnapshot(t *testing.T) {
	r := newRepo(t)
	r.write("README", "hello\n", 0o644)
	r.write("run.sh", "#!/bin/sh\n", 0o755)
	r.write("src/a.go", "package a\n", 0o644)
	r.write("src/b.go", "package a\n", 0o644)
	r.write("docs/guide.md", "guide\n", 0o644)
	first := scopeAll(r.commit())
	files := []string{"README", "run.sh", "src/a.go"}
	dirs := []string{".", "src"}
	m := manifestFor(t, first, files, dirs)
	rec := &Record{V: SchemaVersion, L1: strings.Repeat("a", 64), Manifest: m}
	shape := m.Shape()

	// (a) and (f): unchanged tree, root listed as ".".
	got, ok := shape.Fill(first)
	if !ok {
		t.Fatal("Fill on the unchanged tree: ok false")
	}
	if got.Digest() != m.Digest() {
		t.Fatalf("Fill on the unchanged tree:\n got %+v\nwant %+v", got, m)
	}
	if ClaimOf(rec.L1, got, nil) != rec.ID()[:32] {
		t.Fatal("claim of the filled manifest differs from the record's")
	}
	if got.Dirs[0][0] != "." {
		t.Fatalf("root listed as %q, want \".\"", got.Dirs[0][0])
	}

	// A file that was not read changes: still the same manifest.
	r.write("docs/guide.md", "changed\n", 0o644)
	if got, ok := shape.Fill(scopeAll(r.commit())); !ok || got.Digest() != m.Digest() {
		t.Fatalf("unread file change: ok=%v, digest equal=%v", ok, got.Digest() == m.Digest())
	}

	// (b) a read file changes.
	r.write("src/a.go", "package a // v2\n", 0o644)
	changed := scopeAll(r.commit())
	got, ok = shape.Fill(changed)
	if !ok {
		t.Fatal("content change: ok false")
	}
	if got.Digest() == m.Digest() {
		t.Fatal("content change: digest unchanged")
	}
	if ClaimOf(rec.L1, got, nil) == rec.ID()[:32] {
		t.Fatal("content change: claim unchanged")
	}
	if got.Shape().Tag() != shape.Tag() {
		t.Fatal("content change: filled manifest has another shape")
	}

	// (d) a file is added to a listed directory.
	r.write("src/a.go", "package a\n", 0o644)
	r.write("src/new.go", "package a\n", 0o644)
	got, ok = shape.Fill(scopeAll(r.commit()))
	if !ok {
		t.Fatal("added file: ok false")
	}
	if got.Digest() == m.Digest() {
		t.Fatal("added file in listed dir: digest unchanged")
	}
	// A file added at the root (listed as ".") counts too.
	r.remove("src/new.go")
	r.write("NEW", "x\n", 0o644)
	got, ok = shape.Fill(scopeAll(r.commit()))
	if !ok || got.Digest() == m.Digest() {
		t.Fatalf("added file at root: ok=%v, digest changed=%v", ok, got.Digest() != m.Digest())
	}
	r.remove("NEW")

	// (e) a path outside the scope.
	snap := r.commit()
	if _, ok := shape.Fill(snap.Scope(glob.MustCompile([]string{"src"}))); ok {
		t.Fatal("Fill with README outside the scope: ok true")
	}

	// (c) a read file is removed.
	r.remove("src/a.go")
	if _, ok := shape.Fill(scopeAll(r.commit())); ok {
		t.Fatal("removed file: ok true")
	}

	// A listed directory that is gone.
	r.write("src/a.go", "package a\n", 0o644)
	sd := Shape{Tracker: "atime", Files: []string{"README"}, Dirs: []string{"gone"}}
	if _, ok := sd.Fill(scopeAll(r.commit())); ok {
		t.Fatal("missing directory: ok true")
	}
}

func TestNormalizedShapeAndDigestStableUnderReordering(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 200; iter++ {
		nf, nd := rng.Intn(12), rng.Intn(6)
		used := map[string]bool{}
		path := func() string {
			for {
				p := fmt.Sprintf("d%d/f%d", rng.Intn(5), rng.Intn(50))
				if rng.Intn(4) == 0 {
					p = "."
				}
				if !used[p] {
					used[p] = true
					return p
				}
			}
		}
		var m Manifest
		m.Tracker = []string{"atime", "none"}[rng.Intn(2)]
		for i := 0; i < nf; i++ {
			m.Files = append(m.Files, [3]string{path(), "100644", fmt.Sprint(rng.Int63())})
		}
		used = map[string]bool{}
		for i := 0; i < nd; i++ {
			m.Dirs = append(m.Dirs, [2]string{path(), fmt.Sprint(rng.Int63())})
		}
		shuffled := Manifest{Tracker: m.Tracker, Files: append([][3]string(nil), m.Files...), Dirs: append([][2]string(nil), m.Dirs...)}
		rng.Shuffle(len(shuffled.Files), func(i, j int) { shuffled.Files[i], shuffled.Files[j] = shuffled.Files[j], shuffled.Files[i] })
		rng.Shuffle(len(shuffled.Dirs), func(i, j int) { shuffled.Dirs[i], shuffled.Dirs[j] = shuffled.Dirs[j], shuffled.Dirs[i] })
		m.Normalize()
		shuffled.Normalize()
		if m.Shape().Tag() != shuffled.Shape().Tag() {
			t.Fatalf("iter %d: shape tag depends on order:\n%+v\n%+v", iter, m, shuffled)
		}
		if m.Digest() != shuffled.Digest() {
			t.Fatalf("iter %d: digest depends on order:\n%+v\n%+v", iter, m, shuffled)
		}
	}
}
