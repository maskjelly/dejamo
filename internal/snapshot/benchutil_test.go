package snapshot

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func benchRepo(tb testing.TB, root string, n int) {
	tb.Helper()
	gitb := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			tb.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		tb.Fatal(err)
	}
	gitb("init", "-q")
	gitb("config", "gc.auto", "0")
	gitb("config", "maintenance.auto", "false")
	for i := 0; i < n; i++ {
		p := filepath.Join(root, fmt.Sprintf("d%02d", i%50), fmt.Sprintf("f%04d.txt", i))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(fmt.Sprintf("file %d\nline two\n", i)), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	gitb("add", "-A")
	gitb("commit", "-qm", "c")
}
