//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// smokeRequireNS skips the test unless dejamo doctor says namespace isolation
// works on this machine.
func smokeRequireNS(t *testing.T, m *machine) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("namespace isolation exists only on Linux")
	}
	res := m.dejamo(t, realDir(t), nil, "doctor")
	for _, l := range strings.Split(res.Stdout, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "isolation" {
			if f[1] != "ns:" {
				t.Skipf("namespace isolation does not work here: dejamo doctor says %q", strings.TrimSpace(l))
			}
			return
		}
	}
	t.Fatalf("dejamo doctor printed no isolation line:\n%s%s", res.Stdout, res.Stderr)
}

// smokeInterfaces returns the network interfaces named in /proc/net/dev.
func smokeInterfaces(log string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		name, _, ok := strings.Cut(l, ":")
		if ok && !strings.Contains(name, "|") {
			out = append(out, strings.TrimSpace(name))
		}
	}
	return out
}

// A user is promised that under --isolation ns a task cannot reach anything
// of the machine it was not given: the invoking environment and home, files
// outside the repository, the network and other processes.
func TestSmokeNamespaceIsolation(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	smokeRequireNS(t, m)
	writeFile(t, m.home, "user/.netrc", "machine example.invalid password secret-e2e\n")
	outside := filepath.Join(realDir(t), "host-secret.txt")
	if err := os.WriteFile(outside, []byte("host-secret-e2e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := smokeRepo(t, map[string]string{
		"dejamo.json": smokeConfig(t, map[string]any{"tasks": map[string]any{
			"env":     `env; echo "home=$HOME"; ls -A "$HOME"; echo end`,
			"outside": `if cat ` + outside + `; then echo LEAKED; exit 1; fi; echo hidden`,
			"net":     "cat /proc/net/dev",
			"netok":   map[string]any{"run": "cat /proc/net/dev", "network": true},
			"procs":   `for p in /proc/[0-9]*; do echo "$p $(cat $p/comm 2>/dev/null)"; done`,
		}}),
	})
	env := []string{"GITHUB_TOKEN=secret-e2e", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=secret-e2e"}
	rep := smokeJSON(t, m, repo, env, 0, "run", "--isolation", "ns")
	if rep.Isolation != "ns" {
		t.Fatalf("isolation %q, want ns", rep.Isolation)
	}
	smokeWant(t, rep, smokeAll("passed", "env", "outside", "net", "netok", "procs"))

	log := smokeLog(t, rep.task(t, "env"))
	for _, bad := range []string{"GITHUB_TOKEN", "ACTIONS_ID_TOKEN_REQUEST_TOKEN", "secret-e2e"} {
		if strings.Contains(log, bad) {
			t.Errorf("the task saw %q:\n%s", bad, log)
		}
	}
	smokeCheckEmptyHome(t, log, filepath.Join(m.home, "user"))

	if log := smokeLog(t, rep.task(t, "outside")); strings.Contains(log, "host-secret-e2e") {
		t.Errorf("the task read %s:\n%s", outside, log)
	}

	if got := smokeInterfaces(smokeLog(t, rep.task(t, "net"))); strings.Join(got, ",") != "lo" {
		t.Errorf("task without network sees interfaces %q, want just lo", got)
	}
	if got := smokeInterfaces(smokeLog(t, rep.task(t, "netok"))); len(got) < 2 {
		t.Errorf("task with network: true sees interfaces %q, want the host's", got)
	}

	// pid 1 is dejamo's init, then the task's shell and whatever it started:
	// the test process, dejamo itself and the rest of the machine are absent.
	procs := strings.Split(strings.TrimSpace(smokeLog(t, rep.task(t, "procs"))), "\n")
	if len(procs) > 4 {
		t.Errorf("task sees %d processes, want only its own:\n%s", len(procs), strings.Join(procs, "\n"))
	}
	if !strings.HasPrefix(procs[0], "/proc/1 ") {
		t.Errorf("task's processes do not start at pid 1:\n%s", strings.Join(procs, "\n"))
	}
	for _, p := range procs {
		if strings.Contains(p, ".test") || strings.Contains(p, "systemd") {
			t.Errorf("task sees a host process: %s", p)
		}
	}
}
