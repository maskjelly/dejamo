package view_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/view"
)

// tableRow is one way a task can touch its view.
type tableRow struct {
	name string
	// content is true when the task obtains file content: such a row must
	// be detected.
	content bool
	// avail returns a reason when the scenario cannot run here.
	avail func() string
	do    func(t *testing.T, v *view.View, tmp string)
	// gap names a recorded platform gap: the row is expected to go unseen.
	gap string
}

func needTool(name string) func() string {
	return func() string {
		if _, err := exec.LookPath(name); err != nil {
			return name + " not installed"
		}
		return ""
	}
}

func needGNU(tool string) func() string {
	return func() string {
		out, err := exec.Command(tool, "--version").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "GNU") {
			return "needs GNU " + tool
		}
		return ""
	}
}

func onlyOn(goos string) func() string {
	return func() string {
		if runtime.GOOS != goos {
			return goos + " only"
		}
		return ""
	}
}

func readOf(t *testing.T, p string) {
	t.Helper()
	if _, err := os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
}

// TestReadScenarioTable logs, for this platform and file system, whether each
// way of touching a view file is seen. Run it with TMPDIR on the file system
// to examine.
func TestReadScenarioTable(t *testing.T) {
	f := newFixture(t)
	rows := []tableRow{
		{name: "plain read (os.ReadFile)", content: true, do: func(t *testing.T, v *view.View, _ string) { readOf(t, vp(v, "src/a.txt")) }},
		{name: "cat", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "cat", "src/a.txt") }},
		{name: "head -c 1", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "head", "-c", "1", "src/a.txt") }},
		{name: "mmap", content: true, do: func(t *testing.T, v *view.View, _ string) { mmapByte(t, vp(v, "src/a.txt"), 0) }},
		{name: "exec script (./script.sh)", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, vp(v, "src"), "./script.sh") }},
		{name: "exec binary (./tool)", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, vp(v, "src"), "./tool", "hi") }},
		{name: "read through symlinked dir", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "cat", "linkdir/a.txt") }},
		{name: "read through file symlink", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "cat", "src/link.txt") }},
		{name: "read through hard link in view", content: true, do: func(t *testing.T, v *view.View, _ string) {
			hl := vp(v, "src/hl")
			if err := os.Link(vp(v, "src/a.txt"), hl); err != nil {
				t.Skip(err)
			}
			readOf(t, hl)
		}},
		{name: "read through hard link outside view", content: true, do: func(t *testing.T, v *view.View, tmp string) {
			hl := filepath.Join(tmp, "hl")
			if err := os.Link(vp(v, "src/a.txt"), hl); err != nil {
				t.Skip(err)
			}
			readOf(t, hl)
		}},
		{name: "pread at offset (3 MB file)", content: true, do: func(t *testing.T, v *view.View, _ string) {
			fh, err := os.Open(vp(v, "src/big.bin"))
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			if _, err := fh.ReadAt(make([]byte, 1), bigSize-1); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "large file read (3 MB)", content: true, do: func(t *testing.T, v *view.View, _ string) { readOf(t, vp(v, "src/big.bin")) }},
		{name: "grep -r src/sub", content: true, do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "grep", "-r", "needle", "src/sub") }},
		{name: "dd if=", content: true, do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "dd", "if=src/a.txt", "of="+filepath.Join(tmp, "out"))
		}},
		{name: "stat only", do: func(t *testing.T, v *view.View, _ string) {
			if _, err := os.Stat(vp(v, "src/a.txt")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "open without read", do: func(t *testing.T, v *view.View, _ string) {
			fh, err := os.Open(vp(v, "src/a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			fh.Close()
		}},
		{name: "append", do: func(t *testing.T, v *view.View, _ string) { sh(t, v.Dir, "echo more >> src/a.txt") }},
		{name: "overwrite", do: func(t *testing.T, v *view.View, _ string) { sh(t, v.Dir, "echo new > src/a.txt") }},
		{name: "chmod", do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "chmod", "600", "src/a.txt") }},
		{name: "ls src/sub", do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "ls", "src/sub") }},
		{name: "find .", do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "find", ".", "-name", "x") }},
		{name: "delete", do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "rm", "src/a.txt") }},
		{name: "rename", do: func(t *testing.T, v *view.View, _ string) { run(t, v.Dir, "mv", "src/a.txt", "src/a2.txt") }},
		{name: "cp (plain)", content: true, do: func(t *testing.T, v *view.View, tmp string) {
			args := []string{"src/a.txt", filepath.Join(tmp, "c")}
			if runtime.GOOS == "linux" {
				args = append([]string{"--reflink=never"}, args...)
			}
			run(t, v.Dir, "cp", args...)
		}},
		{name: "cp --reflink=auto", content: true, avail: needGNU("cp"), do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "cp", "--reflink=auto", "src/a.txt", filepath.Join(tmp, "c"))
		}},
		{name: "cp --reflink=always", content: true, avail: needGNU("cp"), do: func(t *testing.T, v *view.View, tmp string) {
			cmd := exec.Command("cp", "--reflink=always", "src/a.txt", filepath.Join(tmp, "c"))
			cmd.Dir = v.Dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Skipf("file system cannot reflink: %s", strings.TrimSpace(string(out)))
			}
		}},
		{name: "cp -c (clonefile)", content: true, avail: onlyOn("darwin"), gap: "darwin: TestKnownGapCloneCopyIsUndetected", do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "cp", "-c", "src/a.txt", filepath.Join(tmp, "c"))
		}},
		{name: "tar --atime-preserve=replace", content: true, avail: needGNU("tar"), do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "tar", "--atime-preserve=replace", "-cf", filepath.Join(tmp, "x.tar"), "src/a.txt")
		}},
		{name: "tar --atime-preserve=system", content: true, avail: needGNU("tar"), gap: noatimeGap, do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "tar", "--atime-preserve=system", "-cf", filepath.Join(tmp, "x.tar"), "src/a.txt")
		}},
		{name: "read, then touch -a back", content: true, gap: atimeOnlyGap, do: func(t *testing.T, v *view.View, _ string) { restoreAtimeOnly(t, v, true) }},
		{name: "read, then os.Chtimes back", content: true, do: func(t *testing.T, v *view.View, _ string) {
			p := vp(v, "src/a.txt")
			readOf(t, p)
			fi, _ := os.Lstat(p)
			if err := os.Chtimes(p, fsx.Sentinel, fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "rsync", content: true, avail: needTool("rsync"), do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "rsync", "src/a.txt", filepath.Join(tmp, "r"))
		}},
	}
	rows = append(rows, platformRows()...)

	var table []string
	for _, r := range rows {
		r := r
		t.Run(r.name, func(t *testing.T) {
			if r.avail != nil {
				if why := r.avail(); why != "" {
					table = append(table, fmt.Sprintf("| %-34s | %-7v | n/a (%s) |", r.name, r.content, why))
					t.Skip(why)
				}
			}
			v := f.view(t)
			tmp := t.TempDir()
			ok := false
			defer func() {
				if !ok {
					table = append(table, fmt.Sprintf("| %-34s | %-7v | n/a (skipped or failed) |", r.name, r.content))
				}
			}()
			r.do(t, v, tmp)
			u := probe(t, v)
			reads := f.fileReads(u)
			detected := len(reads) > 0
			ok = true
			verdict := fmt.Sprintf("read=%v %q listed=%q", detected, reads, u.Listed)
			switch {
			case r.content && !detected && r.gap != "" && strings.HasPrefix(r.gap, runtime.GOOS+":"):
				verdict += "  KNOWN GAP (" + r.gap + ")"
			case r.content && !detected:
				verdict += "  UNDETECTED READ"
				t.Errorf("%s obtained file content but Probe saw no read", r.name)
			}
			table = append(table, fmt.Sprintf("| %-34s | %-7v | %s |", r.name, r.content, verdict))
		})
	}
	t.Logf("scenario table (%s, TMPDIR=%s, TrackerWorks=%v):\n| scenario | content | observed |\n%s",
		runtime.GOOS, os.TempDir(), view.TrackerWorks(t.TempDir()), strings.Join(table, "\n"))
}
