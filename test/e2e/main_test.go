//go:build e2e

// Package e2e drives a built dejamo binary from the outside, the way a user or
// a CI job does. It is not part of "go test ./...": build the binary first
// and pass its path.
//
//	go test -tags e2e -count=1 ./test/e2e -args -dejamo "$PWD/bin/dejamo"
package e2e

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var dejamoBin = flag.String("dejamo", "", "path to the dejamo binary under test")

func TestMain(m *testing.M) {
	flag.Parse()
	if *dejamoBin == "" {
		fmt.Fprintln(os.Stderr, `e2e: pass the binary under test: go test -tags e2e ./test/e2e -args -dejamo "$PWD/bin/dejamo"`)
		os.Exit(2)
	}
	abs, err := filepath.Abs(*dejamoBin)
	if err == nil {
		_, err = os.Stat(abs)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(2)
	}
	*dejamoBin = abs
	os.Exit(m.Run())
}

// machine stands for one computer: its own dejamo home and signing key. Runs
// from different machines share results only through a store.
type machine struct {
	home string
}

// newMachine returns a machine with an empty dejamo home.
func newMachine(t *testing.T) *machine {
	t.Helper()
	return &machine{home: realDir(t)}
}

// result is what one invocation of dejamo printed and how it ended.
type result struct {
	Stdout, Stderr string
	Code           int
}

// dejamo runs the binary in dir with a clean environment: only PATH, an empty
// HOME, this machine's dejamo home and whatever env adds ("NAME=value").
func (m *machine) dejamo(t *testing.T, dir string, env []string, args ...string) result {
	t.Helper()
	cmd := exec.Command(*dejamoBin, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(m.home, "user"),
		"DEJAMO_HOME=" + filepath.Join(m.home, "dejamo"),
		"DEJAMO_KEY_FILE=" + filepath.Join(m.home, "dejamo", "key.json"),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	}, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{Stdout: out.String(), Stderr: errb.String()}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		res.Code = exit.ExitCode()
	case err != nil:
		t.Fatalf("dejamo %s: %v", strings.Join(args, " "), err)
	}
	return res
}

// realDir returns a new temporary directory with symbolic links resolved, so
// that paths compare equal to what dejamo and git print.
func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// git runs git in dir and returns its output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// writeFile writes content to rel below root, creating directories.
func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
