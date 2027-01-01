package engine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/engine"
	"github.com/maskjelly/dejamo/internal/trust"
)

func skipWithoutZstd(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd is not installed")
	}
}

// packRepo creates a repository whose setup command counts its runs in
// counter and installs node_modules/x/seen (a copy of package.json) and
// node_modules/x/n (the count so far), so that every installation differs.
func packRepo(t *testing.T, counter string, trustSection map[string]any) string {
	t.Helper()
	extra := map[string]any{"setup": "echo x >> " + counter +
		" && mkdir -p node_modules/x && cp package.json node_modules/x/seen && wc -l < " + counter + " > node_modules/x/n"}
	if trustSection != nil {
		extra["trust"] = trustSection
	}
	return newRepo(t, map[string]string{
		"package.json": `{"name":"p","version":"1.0.0"}`,
		".gitignore":   "node_modules\n",
		"src/a.txt":    "a0\n",
		"dejamo.json":  cfgJSON(t, map[string]any{"t": "cat src/a.txt && cat node_modules/x/seen"}, extra),
	})
}

// bump changes the task's input so that the task, and so setup, must run.
func bump(t *testing.T, repo string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repo, "src", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, repo, "src/a.txt", string(b)+"+\n")
}

// switchMachine gives the test a new DEJAMO_HOME and signing key file, and
// drops the repository's own store so that only shared stores carry records
// from the previous machine.
func switchMachine(t *testing.T, repo string) (key string) {
	t.Helper()
	t.Setenv("DEJAMO_HOME", t.TempDir())
	key = filepath.Join(t.TempDir(), "key.json")
	t.Setenv("DEJAMO_KEY_FILE", key)
	if err := os.RemoveAll(filepath.Join(repo, ".git", "dejamo", "store")); err != nil {
		t.Fatal(err)
	}
	return key
}

func dropEnvs(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(os.Getenv("DEJAMO_HOME"), "env")); err != nil {
		t.Fatal(err)
	}
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func archiveOf(cache string, rep *engine.Report) string {
	return filepath.Join(cache, rep.Setup.Key+".tar.zst")
}

func wantPack(t *testing.T, rep *engine.Report, action string) {
	t.Helper()
	if rep.Pack == nil || rep.Pack.Action != action {
		t.Errorf("Pack = %+v, want %s\n%s", rep.Pack, action, describe(rep))
	}
}

func wantNoRestore(t *testing.T, rep *engine.Report) {
	t.Helper()
	if rep.Pack != nil && rep.Pack.Action == "restored" {
		t.Errorf("Pack = %+v, want no restore\n%s", rep.Pack, describe(rep))
	}
	wantSetup(t, rep, engine.StatusPassed)
}

// wantInstalled checks that the task passed and saw the installation of
// repository p.
func wantInstalled(t *testing.T, rep *engine.Report) {
	t.Helper()
	o := wantStatus(t, rep, "t", engine.StatusPassed)
	if o.Status == engine.StatusPassed && !strings.Contains(readLog(t, o), `"name":"p"`) {
		t.Errorf("task log lacks the installed file: %q", readLog(t, o))
	}
}

var ciTrust = map[string]any{
	"github":    ghRule(),
	"isolation": map[string]any{"ci": []string{"view"}},
	"deps":      map[string]any{"ci": []string{"none", "host", "setup"}},
}

func TestPackRoundTripOnOneMachine(t *testing.T) {
	skipWithoutZstd(t)
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cache := tempDir(t)
	repo := packRepo(t, counter, nil)
	rep := run(t, engine.Options{Root: repo, EnvCache: cache})
	wantInstalled(t, rep)
	wantSetup(t, rep, engine.StatusPassed)
	wantPack(t, rep, "created")
	archive := archiveOf(cache, rep)
	fi, err := os.Stat(archive)
	if err != nil {
		t.Fatalf("no archive: %v", err)
	}
	if rep.Pack != nil && (rep.Pack.Path != archive || rep.Pack.Bytes != fi.Size()) {
		t.Errorf("Pack = %+v, want path %s and %d bytes", rep.Pack, archive, fi.Size())
	}

	dropEnvs(t)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cache})
	wantInstalled(t, rep)
	wantPack(t, rep, "restored")
	wantSetup(t, rep, engine.StatusHit)
	if n := countLines(t, counter); n != 1 {
		t.Errorf("setup ran %d times, want 1", n)
	}
}

func TestPackTravelsToAMachineThatTrustsItsMaker(t *testing.T) {
	skipWithoutZstd(t)
	keyA := isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cacheA, cacheB, sharedDir := tempDir(t), tempDir(t), tempDir(t)
	stores := []string{"dir:" + sharedDir}
	repo := packRepo(t, counter, nil)
	rep := run(t, engine.Options{Root: repo, EnvCache: cacheA, Stores: stores})
	wantPack(t, rep, "created")
	archiveA := archiveOf(cacheA, rep)
	ka, err := trust.LoadOrCreateKey(keyA)
	if err != nil {
		t.Fatal(err)
	}

	// Machine B does not know A's key.
	switchMachine(t, repo)
	archiveB := filepath.Join(cacheB, filepath.Base(archiveA))
	copyFile(t, archiveA, archiveB)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cacheB, Stores: stores})
	wantInstalled(t, rep)
	wantNoRestore(t, rep)
	if !warned(rep, "packed environment in the cache is not used") {
		t.Errorf("no warning that the archive is not used: %q", rep.Warnings)
	}
	if n := countLines(t, counter); n != 2 {
		t.Errorf("setup ran %d times, want 2", n)
	}

	// B trusts A as a developer.
	write(t, repo, "dejamo.json", cfgJSON(t, map[string]any{"t": "cat src/a.txt && cat node_modules/x/seen"}, map[string]any{
		"setup": "echo x >> " + counter + " && mkdir -p node_modules/x && cp package.json node_modules/x/seen && wc -l < " + counter + " > node_modules/x/n",
		"trust": map[string]any{"keys": []any{map[string]any{"name": "a", "public": ka.PublicString(), "tier": "dev"}}},
	}))
	commit(t, repo)
	dropEnvs(t)
	copyFile(t, archiveA, archiveB)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cacheB, Stores: stores})
	wantInstalled(t, rep)
	wantPack(t, rep, "restored")
	wantSetup(t, rep, engine.StatusHit)
	if n := countLines(t, counter); n != 2 {
		t.Errorf("setup ran %d times, want 2", n)
	}
}

func TestTamperedPackIsNotUnpacked(t *testing.T) {
	skipWithoutZstd(t)
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cache := tempDir(t)
	repo := packRepo(t, counter, nil)
	rep := run(t, engine.Options{Root: repo, EnvCache: cache})
	wantPack(t, rep, "created")
	archive := archiveOf(cache, rep)
	b, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0x01
	if err := os.WriteFile(archive, b, 0o644); err != nil {
		t.Fatal(err)
	}

	dropEnvs(t)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cache})
	wantInstalled(t, rep)
	wantNoRestore(t, rep)
	if !warned(rep, "its digest is not the one a record names") {
		t.Errorf("warnings %q do not say the digest is unknown", rep.Warnings)
	}
	if n := countLines(t, counter); n != 2 {
		t.Errorf("setup ran %d times, want 2", n)
	}
	// What the task saw came from this setup: the second installation.
	n, err := os.ReadFile(filepath.Join(envDir(t, rep), "v", filepath.Base(repo), "node_modules", "x", "n"))
	if err != nil || strings.TrimSpace(string(n)) != "2" {
		t.Errorf("installed count = %q (%v), want 2", n, err)
	}
}

func TestPackOfAnotherEnvironmentUnderTheRightNameIsNotUsed(t *testing.T) {
	skipWithoutZstd(t)
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cache, otherCache := tempDir(t), tempDir(t)
	repo := packRepo(t, counter, nil)
	rep := run(t, engine.Options{Root: repo, EnvCache: cache})
	wantPack(t, rep, "created")
	archive := archiveOf(cache, rep)

	other := packRepo(t, filepath.Join(tempDir(t), "count"), nil)
	write(t, other, "package.json", `{"name":"q"}`)
	commit(t, other)
	orep := run(t, engine.Options{Root: other, EnvCache: otherCache})
	wantPack(t, orep, "created")
	copyFile(t, archiveOf(otherCache, orep), archive)

	dropEnvs(t)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cache})
	wantInstalled(t, rep)
	wantNoRestore(t, rep)
	if !warned(rep, "packed environment in the cache is not used") {
		t.Errorf("no warning that the archive is not used: %q", rep.Warnings)
	}
	if n := countLines(t, counter); n != 2 {
		t.Errorf("setup ran %d times, want 2", n)
	}
}

func TestSharedStageDoesNotUseADevelopersPack(t *testing.T) {
	skipWithoutZstd(t)
	keyA := isolate(t)
	ka, err := trust.LoadOrCreateKey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	counter := filepath.Join(tempDir(t), "count")
	cache := tempDir(t)
	repo := packRepo(t, counter, map[string]any{
		"keys": []any{map[string]any{"name": "a", "public": ka.PublicString(), "tier": "dev"}},
	})

	// Made at stage local, offered under the name stage pr looks for.
	rep := run(t, engine.Options{Root: repo, EnvCache: cache})
	wantPack(t, rep, "created")
	local := archiveOf(cache, rep)
	env := shared(t, engine.Options{Root: repo, Stage: "pr", EnvOnly: true})
	if env.EnvID == "" || len(env.Packs) != 0 {
		t.Errorf("pr: EnvID %q, Packs %v; want an id and no packs", env.EnvID, env.Packs)
	}
	copyFile(t, local, filepath.Join(cache, env.EnvID+".tar.zst"))
	bump(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", EnvCache: cache})
	wantInstalled(t, rep)
	wantNoRestore(t, rep)
	if !warned(rep, "packed environment in the cache is not used") {
		t.Errorf("no warning that the archive is not used: %q", rep.Warnings)
	}
	// A self-signed run at a shared stage packs nothing.
	if rep.Pack != nil {
		t.Errorf("Pack = %+v, want none for results that stay on this machine", rep.Pack)
	}
	fresh := tempDir(t)
	bump(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", EnvCache: fresh})
	wantInstalled(t, rep)
	if rep.Pack != nil {
		t.Errorf("Pack = %+v, want none", rep.Pack)
	}
	if entries, _ := os.ReadDir(fresh); len(entries) != 0 {
		t.Errorf("cache directory holds %d entries, want none", len(entries))
	}

	// Made at stage pr, signed by the developer's key: still tier dev.
	devCache := tempDir(t)
	bump(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", EnvCache: devCache, Signer: ka})
	wantPack(t, rep, "created")
	before := countLines(t, counter)
	bump(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "pr", EnvCache: devCache, Signer: ka})
	wantInstalled(t, rep)
	wantNoRestore(t, rep)
	if !warned(rep, "not trusted here") {
		t.Errorf("warnings %q do not say the record is not trusted", rep.Warnings)
	}
	if n := countLines(t, counter); n != before+1 {
		t.Errorf("setup ran %d more times, want 1", n-before)
	}
}

func TestPackFromCIIsUsedByCI(t *testing.T) {
	skipWithoutZstd(t)
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cacheA, cacheB, sharedDir := tempDir(t), tempDir(t), tempDir(t)
	stores := []string{"dir:" + sharedDir}
	repo := packRepo(t, counter, ciTrust)
	rep := shared(t, engine.Options{Root: repo, Stage: "pr", EnvCache: cacheA, Stores: stores, Signer: &ghSigner{}, JWKS: jwks()})
	wantInstalled(t, rep)
	wantPack(t, rep, "created")
	archive := archiveOf(cacheA, rep)

	switchMachine(t, repo)
	copyFile(t, archive, filepath.Join(cacheB, filepath.Base(archive)))
	bump(t, repo)
	rep = shared(t, engine.Options{Root: repo, Stage: "main", EnvCache: cacheB, Stores: stores, Signer: &ghSigner{}, JWKS: jwks()})
	wantInstalled(t, rep)
	wantPack(t, rep, "restored")
	wantSetup(t, rep, engine.StatusHit)
	if n := countLines(t, counter); n != 1 {
		t.Errorf("setup ran %d times, want 1", n)
	}
}

func TestEnvOnlyListsTrustedPacksNewestFirst(t *testing.T) {
	skipWithoutZstd(t)
	keyA := isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cache := tempDir(t)
	repo := packRepo(t, counter, nil)
	hex24, hex64 := regexp.MustCompile(`^[0-9a-f]{24}$`), regexp.MustCompile(`^[0-9a-f]{64}$`)

	env := run(t, engine.Options{Root: repo, EnvOnly: true})
	if !hex24.MatchString(env.EnvID) || len(env.Packs) != 0 {
		t.Errorf("before any pack: EnvID %q, Packs %v", env.EnvID, env.Packs)
	}
	if len(env.Outcomes) != 0 || countLines(t, counter) != 0 {
		t.Errorf("EnvOnly ran something: %d outcomes, counter %d", len(env.Outcomes), countLines(t, counter))
	}

	var sums []string
	for i := 0; i < 4; i++ {
		if i > 0 {
			time.Sleep(1100 * time.Millisecond) // records are named to the second
			dropEnvs(t)
			if err := os.Remove(filepath.Join(cache, env.EnvID+".tar.zst")); err != nil {
				t.Fatal(err)
			}
			bump(t, repo)
		}
		rep := run(t, engine.Options{Root: repo, EnvCache: cache})
		wantPack(t, rep, "created")
		archive := archiveOf(cache, rep)
		if filepath.Base(archive) != env.EnvID+".tar.zst" {
			t.Errorf("archive %s, EnvID %s", archive, env.EnvID)
		}
		sums = append([]string{fileSum(t, archive)}, sums...)
		got := run(t, engine.Options{Root: repo, EnvOnly: true})
		want := sums
		if len(want) > 3 {
			want = want[:3]
		}
		if strings.Join(got.Packs, ",") != strings.Join(want, ",") {
			t.Errorf("after %d packs: Packs = %v, want %v", i+1, got.Packs, want)
		}
		for _, s := range got.Packs {
			if !hex64.MatchString(s) {
				t.Errorf("Packs holds %q", s)
			}
		}
	}

	// Another machine's key is not trusted.
	otherFile := filepath.Join(t.TempDir(), "k.json")
	t.Setenv("DEJAMO_KEY_FILE", otherFile)
	if got := run(t, engine.Options{Root: repo, EnvOnly: true}); got.EnvID != env.EnvID || len(got.Packs) != 0 {
		t.Errorf("with another key: EnvID %q, Packs %v; want %s and none", got.EnvID, got.Packs, env.EnvID)
	}
	t.Setenv("DEJAMO_KEY_FILE", keyA)
	// Nor is a developer's record at a shared stage, whose environment differs.
	if got := shared(t, engine.Options{Root: repo, Stage: "pr", EnvOnly: true}); got.EnvID == env.EnvID || len(got.Packs) != 0 {
		t.Errorf("at pr: EnvID %q, Packs %v; want another id and none", got.EnvID, got.Packs)
	}
}

func TestWithoutEnvCacheNothingIsPacked(t *testing.T) {
	skipWithoutZstd(t)
	isolate(t)
	counter := filepath.Join(tempDir(t), "count")
	cache := tempDir(t)
	repo := packRepo(t, counter, nil)
	rep := run(t, engine.Options{Root: repo})
	wantInstalled(t, rep)
	if rep.Pack != nil {
		t.Errorf("Pack = %+v without EnvCache", rep.Pack)
	}

	// An archive exists and is trusted, but no run is told about the cache.
	dropEnvs(t)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo, EnvCache: cache})
	wantPack(t, rep, "created")
	archive := archiveOf(cache, rep)
	sum := fileSum(t, archive)
	dropEnvs(t)
	bump(t, repo)
	rep = run(t, engine.Options{Root: repo})
	wantInstalled(t, rep)
	wantSetup(t, rep, engine.StatusPassed)
	if rep.Pack != nil {
		t.Errorf("Pack = %+v without EnvCache", rep.Pack)
	}
	if n := countLines(t, counter); n != 3 {
		t.Errorf("setup ran %d times, want 3", n)
	}
	if fileSum(t, archive) != sum {
		t.Error("the archive changed")
	}
}
