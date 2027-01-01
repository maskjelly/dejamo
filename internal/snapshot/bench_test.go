package snapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkFromWorktree5000 freezes a committed repository of 5,000 small
// files without attributes or filters.
func BenchmarkFromWorktree5000(b *testing.B) {
	b.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_AUTHOR_NAME", "t")
	b.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	b.Setenv("GIT_COMMITTER_NAME", "t")
	b.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	root := filepath.Join(b.TempDir(), "repo")
	benchRepo(b, root, 5000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := FromWorktree(root, filepath.Join(b.TempDir(), fmt.Sprint("base", i)), nil); err != nil {
			b.Fatal(err)
		}
	}
}

func benchSetup(b *testing.B) string {
	b.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_AUTHOR_NAME", "t")
	b.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	b.Setenv("GIT_COMMITTER_NAME", "t")
	b.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	root := filepath.Join(b.TempDir(), "repo")
	benchRepo(b, root, 5000)
	return root
}

// Describing a clean work tree from git's index: what every plan pays.
func BenchmarkFromStatus5000(b *testing.B) {
	root := benchSetup(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := FromStatus(root, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// The same with a .gitattributes file that converts nothing on checkout.
func BenchmarkFromStatusWithAttributes5000(b *testing.B) {
	root := benchSetup(b)
	if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("* text=auto eol=lf\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := FromStatus(root, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// Describing a commit's tree: what the plan and gate jobs pay.
func BenchmarkFromTree5000(b *testing.B) {
	root := benchSetup(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := FromTree(root, "HEAD", nil); err != nil {
			b.Fatal(err)
		}
	}
}
