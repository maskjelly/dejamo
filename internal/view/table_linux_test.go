package view_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/maskjelly/dejamo/internal/view"
)

const atimeOnlyGap = ""

func platformRows() []tableRow {
	return []tableRow{
		{name: "read with O_NOATIME", content: true, gap: noatimeGap, do: func(t *testing.T, v *view.View, _ string) {
			fd, err := unix.Open(vp(v, "src/a.txt"), unix.O_RDONLY|unix.O_NOATIME, 0)
			if err != nil {
				t.Skipf("O_NOATIME refused: %v", err)
			}
			defer unix.Close(fd)
			if n, err := unix.Read(fd, make([]byte, 64)); err != nil || n == 0 {
				t.Fatalf("read %d %v", n, err)
			}
		}},
		{name: "copy_file_range", content: true, do: func(t *testing.T, v *view.View, tmp string) {
			in, err := os.Open(vp(v, "src/a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := os.Create(filepath.Join(tmp, "o"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			if _, err := unix.CopyFileRange(int(in.Fd()), nil, int(out.Fd()), nil, 1<<20, 0); err != nil {
				t.Skipf("copy_file_range: %v", err)
			}
		}},
		{name: "sendfile", content: true, do: func(t *testing.T, v *view.View, tmp string) {
			in, err := os.Open(vp(v, "src/a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out, err := os.Create(filepath.Join(tmp, "o"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			if _, err := unix.Sendfile(int(out.Fd()), int(in.Fd()), nil, 1<<20); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "rsync --open-noatime", content: true, avail: needTool("rsync"), gap: noatimeGap, do: func(t *testing.T, v *view.View, tmp string) {
			run(t, v.Dir, "rsync", "--open-noatime", "src/a.txt", filepath.Join(tmp, "r"))
		}},
	}
}

const noatimeGap = "linux: TestKnownGapNoatimeRead"

// A process that owns a file may open it with O_NOATIME (open(2)); reading
// through that descriptor moves neither the access time nor the ctime, so
// the read goes unseen. GNU tar --atime-preserve=system and rsync
// --open-noatime do this. The view's files belong to the user the task runs
// as, so the kernel allows it. Closing the gap needs the sandbox: files the
// task does not own, or a seccomp filter that refuses O_NOATIME. This test
// records the gap; when it starts failing the gap has been closed.
func TestKnownGapNoatimeRead(t *testing.T) {
	f := newFixture(t)
	v := f.view(t)
	fd, err := unix.Open(vp(v, "src/a.txt"), unix.O_RDONLY|unix.O_NOATIME, 0)
	if err != nil {
		t.Skipf("O_NOATIME refused: %v", err)
	}
	buf := make([]byte, 64)
	n, err := unix.Read(fd, buf)
	unix.Close(fd)
	if err != nil {
		t.Fatal(err)
	}
	r := f.fileReads(probe(t, v))
	t.Logf("KNOWN GAP check: read %q with O_NOATIME -> Probe reads %q", buf[:n], r)
	if len(r) != 0 {
		t.Errorf("gap closed? the O_NOATIME read is now detected: %q", r)
	}
}
