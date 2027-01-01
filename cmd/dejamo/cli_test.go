package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShardsMustBeAtLeastOne(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "out"))
	for _, n := range []string{"0", "-3"} {
		code, _, errs := dejamo(t, "plan", "-C", repo, "--github-output", "--shards", n)
		if code != 2 || !strings.Contains(errs, "--shards") {
			t.Errorf("--shards %s: exit %d, stderr %q; want 2 and a message about --shards", n, code, errs)
		}
	}
}

func TestGitHubOutputWithNothingToRun(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	if code, _, errs := dejamo(t, "run", "-C", repo); code != 0 {
		t.Fatalf("run: exit %d\n%s", code, errs)
	}
	out := filepath.Join(t.TempDir(), "out")
	t.Setenv("GITHUB_OUTPUT", out)
	if code, _, errs := dejamo(t, "plan", "-C", repo, "--github-output", "--shards", "4"); code != 0 {
		t.Fatalf("plan: exit %d\n%s", code, errs)
	}
	data, _ := os.ReadFile(out)
	if got := string(data); got != "hits=2\nmisses=0\nmatrix=[]\ntools=[]\n" {
		t.Errorf("GITHUB_OUTPUT = %q", got)
	}
}

func TestOneGroupOfASplitTaskCanBeNamed(t *testing.T) {
	isolate(t)
	files := map[string]string{"other.txt": "o\n"}
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		files["tests/"+n+".test"] = n + "\n"
	}
	files["dejamo.json"] = cfgJSON(t, map[string]any{
		"test":  map[string]any{"run": "cat {files}", "split": map[string]any{"files": []string{"tests/*.test"}, "buckets": 3}},
		"other": "cat other.txt",
	})
	repo := newRepo(t, files)
	_, out, _ := dejamo(t, "plan", "--json", "-C", repo, "test")
	all := parseJSON(t, out)
	if len(all.Tasks) < 2 {
		t.Fatalf("want at least two groups, got %d", len(all.Tasks))
	}
	one := all.Tasks[1].Name
	code, out, errs := dejamo(t, "run", "--json", "-C", repo, one)
	if code != 0 {
		t.Fatalf("run %s: exit %d\n%s", one, code, errs)
	}
	if r := parseJSON(t, out); len(r.Tasks) != 1 || r.Tasks[0].Name != one || r.Tasks[0].Status != "passed" {
		t.Errorf("run %s ran %+v", one, r.Tasks)
	}
	// The rest is still to do, and the group that ran is not run again.
	_, out, _ = dejamo(t, "plan", "--json", "-C", repo)
	r := parseJSON(t, out)
	if r.Counts["hit"] != 1 || r.Counts["miss"] != len(all.Tasks) {
		t.Errorf("after one group: %v, want 1 hit and %d misses", r.Counts, len(all.Tasks))
	}
	// Naming the task as well as a group selects the whole task.
	_, out, _ = dejamo(t, "plan", "--json", "-C", repo, one, "test")
	if r := parseJSON(t, out); len(r.Tasks) != len(all.Tasks) {
		t.Errorf("task and group together selected %d instances, want %d", len(r.Tasks), len(all.Tasks))
	}
	code, _, errs = dejamo(t, "run", "-C", repo, "test[9/3]")
	if code != 2 || !strings.Contains(errs, "test[9/3]") {
		t.Errorf("unknown group: exit %d, stderr %q", code, errs)
	}
}

func TestCommandsWithoutArgumentsRefuseThem(t *testing.T) {
	isolate(t)
	repo := basicRepo(t)
	for _, args := range [][]string{{"key", "extra"}, {"version", "extra"}, {"doctor", "-C", repo, "extra"}, {"init", "-C", repo, "extra"}, {"doctor", "--json"}, {"init", "--store", "git:origin"}} {
		if code, _, _ := dejamo(t, args...); code != 2 {
			t.Errorf("dejamo %s: exit %d, want 2", strings.Join(args, " "), code)
		}
	}
	for _, cmd := range []string{"key", "version", "doctor", "init", "run", "plan", "explain"} {
		code, out, _ := dejamo(t, cmd, "--help")
		if code != 0 || !strings.Contains(out, "Usage:") {
			t.Errorf("dejamo %s --help: exit %d, output %q", cmd, code, out)
		}
	}
	if code, _, errs := dejamo(t, "explain", "-C", repo, "--exit-code"); code != 2 || !strings.Contains(errs, "plan") {
		t.Errorf("explain --exit-code: exit %d, stderr %q", code, errs)
	}
	if code, _, errs := dejamo(t, "plan", "-C", repo, "--files"); code != 2 || !strings.Contains(errs, "explain") {
		t.Errorf("plan --files: exit %d, stderr %q", code, errs)
	}
}

func TestDoctorReportsWhatRunWouldRefuse(t *testing.T) {
	isolate(t)
	repo := newRepo(t, map[string]string{"dejamo.json": `{"tasks":{"a":"cat {files}"}}`})
	code, out, _ := dejamo(t, "doctor", "-C", repo)
	if code != 0 || !strings.Contains(out, "INVALID") || !strings.Contains(out, "{files} without split") {
		t.Errorf("doctor: exit %d, output:\n%s", code, out)
	}
	repo = newRepo(t, map[string]string{"dejamo.json": `{"tasks":{"a":"true"},"trust":{"keys":[{"name":"ann","tier":"dev","public":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}]}}`})
	_, out, _ = dejamo(t, "doctor", "-C", repo)
	if !strings.Contains(out, "1 listed key") || strings.Contains(out, "no trust section") {
		t.Errorf("doctor with a listed key:\n%s", out)
	}
}

func TestJSONReportsSetupAndExplainListsInputs(t *testing.T) {
	isolate(t)
	cfg, _ := json.Marshal(map[string]any{
		"mounts": []string{"deps"},
		"setup":  map[string]any{"run": "mkdir deps && cp lock deps/installed", "files": []string{"lock"}},
		"tasks":  map[string]any{"t": "cat deps/installed src/a.txt"},
	})
	repo := newRepo(t, map[string]string{"lock": "v1\n", "src/a.txt": "a\n", "dejamo.json": string(cfg)})
	type setup struct {
		Status string `json:"status"`
		ID     string `json:"id"`
		Log    string `json:"log"`
	}
	var first struct {
		Setup *setup `json:"setup"`
	}
	code, out, errs := dejamo(t, "run", "--json", "-C", repo)
	if code != 0 {
		t.Fatalf("run: exit %d\n%s", code, errs)
	}
	if err := json.Unmarshal([]byte(out), &first); err != nil || first.Setup == nil || first.Setup.Status != "passed" || first.Setup.ID == "" || first.Setup.Log == "" {
		t.Errorf("first run: setup = %+v (%v)", first.Setup, err)
	}
	// A second task run on the same dependencies finds them installed.
	write(t, repo, "src/a.txt", "a2\n")
	var second struct {
		Setup *setup `json:"setup"`
	}
	_, out, _ = dejamo(t, "run", "--json", "-C", repo)
	if err := json.Unmarshal([]byte(out), &second); err != nil || second.Setup == nil || second.Setup.Status != "hit" || second.Setup.ID != first.Setup.ID {
		t.Errorf("second run: setup = %+v (%v)", second.Setup, err)
	}
	var ex struct {
		Tasks []struct {
			Inputs *struct {
				Tracker string   `json:"tracker"`
				Files   []string `json:"files"`
				Dirs    []string `json:"dirs"`
			} `json:"inputs"`
		} `json:"tasks"`
	}
	_, out, _ = dejamo(t, "explain", "--json", "-C", repo, "t")
	if err := json.Unmarshal([]byte(out), &ex); err != nil || len(ex.Tasks) != 1 || ex.Tasks[0].Inputs == nil {
		t.Fatalf("explain --json: %v\n%s", err, out)
	}
	in := ex.Tasks[0].Inputs
	if len(in.Files) != 1 || in.Files[0] != "src/a.txt" || len(in.Dirs) == 0 {
		t.Errorf("explain inputs = %+v, want the one file read and its directories", in)
	}
	// plan and run do not carry the lists.
	_, out, _ = dejamo(t, "plan", "--json", "-C", repo)
	if strings.Contains(out, `"inputs"`) {
		t.Errorf("plan --json carries inputs:\n%s", out)
	}
}

// A run hands its directories to a copy of the program for removal. Under
// test the program is the test binary, and starting that again would run
// every test again, each of which starts more.
func TestRunsUnderTestDoNotStartTheTestBinary(t *testing.T) {
	if selfRemover != nil {
		t.Fatalf("selfRemover = %q under test, want it unset", selfRemover)
	}
}

func TestRemoveCommandRemovesOnlyWhatARunHandedOver(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{removeCommand}, &out, &errOut); code != 2 {
		t.Errorf("without arguments: exit %d, want 2", code)
	}
	root := t.TempDir()
	lock := filepath.Join(root, "busy")
	kept := filepath.Join(root, "kept")
	gone := filepath.Join(root, "r-1.gone")
	for _, d := range []string{kept, filepath.Join(gone, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if code := run([]string{removeCommand, lock, kept}, &out, &errOut); code != 1 {
		t.Errorf("for a directory no run handed over: exit %d, want 1", code)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a directory no run handed over was removed: %v", err)
	}
	if code := run([]string{removeCommand, lock, gone}, &out, &errOut); code != 0 {
		t.Errorf("for a run's directory: exit %d, want 0", code)
	}
	if _, err := os.Lstat(gone); !os.IsNotExist(err) {
		t.Errorf("the run's directory is still there: %v", err)
	}
}
