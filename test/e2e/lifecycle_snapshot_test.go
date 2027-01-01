//go:build e2e

package e2e

// A defect the lifecycle walk-through found, and the test that keeps it
// fixed: dejamo took an edited file for the unedited one and reused a record
// for content nobody had checked.
//
// The ids of changed files used to come from `git add` against a copy of
// the index. The copy's time is the moment of copying, and git decides
// whether an entry is "racily clean" by comparing it with the index file's
// time. When a file was rewritten with the same size within the second the
// index was written, and the copy was made in a later second, git trusted
// the matching stat and returned the old blob id. dejamo now computes the id
// of every changed file from the bytes on disk.

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLifecycleSameSecondEditIsSeen(t *testing.T) {
	w := lcNewWorld(t, lcNewIssuer(t), map[string]string{"test-a": lcTasks["test-a"]}, lcFiles, nil)
	dir := w.clone(t, "main")
	m := newMachine(t)
	if o := lcDejamo(t, m, dir, nil, "run"); o.status("test-a") != "passed" {
		t.Fatalf("first run: %s (%s)", o.status("test-a"), o.res.Stderr)
	}
	// Stage the unedited file and edit it within the same second.
	for attempt := 0; ; attempt++ {
		if attempt == 5 {
			t.Fatal("could not edit the file within the second the index was written")
		}
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 20*time.Millisecond)))
		sec := time.Now().Unix()
		writeFile(t, dir, "shared/common.txt", "common v1\n")
		git(t, dir, "add", "shared/common.txt")
		writeFile(t, dir, "shared/common.txt", "common v2\n") // same size
		fi, err := os.Stat(dir + "/.git/index")
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().Unix() == sec && fi.ModTime().Unix() == sec {
			break
		}
	}
	// Let the next second begin, so that dejamo's copy of the index is newer.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 100*time.Millisecond)))
	if out := lcGitRun(t, dir, nil, nil, "ls-files", "-m"); !strings.Contains(out, "shared/common.txt") {
		t.Fatalf("git itself does not see the edit: %q", out)
	}
	o := lcDejamo(t, m, dir, nil, "plan")
	if o.status("test-a") != "miss" {
		t.Fatalf("shared/common.txt was edited, yet test-a is %q: dejamo would reuse the record of the unedited file", o.status("test-a"))
	}
	if !strings.Contains(o.why("test-a"), "shared/common.txt changed") {
		t.Fatalf("test-a: why %q", o.why("test-a"))
	}
}
