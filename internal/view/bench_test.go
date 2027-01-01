package view_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/view"
)

// benchScope builds a snapshot of 5,000 small files in 50 directories and
// returns its whole scope.
func benchScope(b *testing.B) *snapshot.Scoped {
	b.Helper()
	b.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := filepath.Join(b.TempDir(), "repo")
	os.MkdirAll(root, 0o755)
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		b.Fatalf("%v %s", err, out)
	}
	for i := 0; i < 5000; i++ {
		p := filepath.Join(root, fmt.Sprintf("d%02d", i%50), fmt.Sprintf("f%04d.txt", i))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(fmt.Sprintf("file %d\n", i)), 0o644)
	}
	snap, err := snapshot.FromWorktree(root, filepath.Join(b.TempDir(), "base"), nil)
	if err != nil {
		b.Fatal(err)
	}
	return snap.Scope(glob.MustCompile([]string{"**"}))
}

// BenchmarkMaterialize5000 materializes a scope of 5,000 small files.
func BenchmarkMaterialize5000(b *testing.B) {
	sc := benchScope(b)
	parent := b.TempDir()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := filepath.Join(parent, fmt.Sprint("v", i))
		if _, err := view.Materialize(sc, dir); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		os.RemoveAll(dir)
		b.StartTimer()
	}
}

// BenchmarkClone5000 copies a materialized view of 5,000 small files.
func BenchmarkClone5000(b *testing.B) {
	sc := benchScope(b)
	parent := b.TempDir()
	proto, err := view.Materialize(sc, filepath.Join(parent, "proto"))
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := filepath.Join(parent, fmt.Sprint("c", i))
		_, err := proto.Clone(dir, nil)
		if errors.Is(err, fsx.ErrNoTreeClone) {
			b.Skip("no tree clones on this file system")
		}
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		os.RemoveAll(dir)
		b.StartTimer()
	}
}

// BenchmarkProbe5000 probes an untouched view of 5,000 small files.
func BenchmarkProbe5000(b *testing.B) {
	sc := benchScope(b)
	v, err := view.Materialize(sc, filepath.Join(b.TempDir(), "v"))
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		u, err := v.Probe()
		if err != nil {
			b.Fatal(err)
		}
		if len(u.Read) != 0 || len(u.Listed) != 0 {
			b.Fatalf("untouched view reports read %d listed %d", len(u.Read), len(u.Listed))
		}
	}
}
