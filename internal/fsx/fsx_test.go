package fsx

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
	// WriteFile applies the umask; force the exact permissions.
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func lstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func markUnread(t *testing.T, path string) {
	t.Helper()
	if err := MarkUnread(path, lstat(t, path).ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestCloneFileContentAndPermissions(t *testing.T) {
	for _, perm := range []os.FileMode{0o644, 0o755} {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		dst := filepath.Join(dir, "dst")
		data := []byte("hello\x00world\n")
		writeFile(t, src, data, perm)
		inherited, err := CloneFile(src, dst, perm)
		if err != nil {
			t.Fatalf("perm %o: %v", perm, err)
		}
		t.Logf("perm %o: timestamps inherited = %v", perm, inherited)
		if got := mustRead(t, dst); !bytes.Equal(got, data) {
			t.Errorf("perm %o: clone content %q, want %q", perm, got, data)
		}
		if got := lstat(t, dst).Mode(); got != perm {
			t.Errorf("perm %o: clone mode %v, want %v", perm, got, perm)
		}
	}
}

func TestCloneFileRefusesExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	writeFile(t, src, []byte("new"), 0o644)
	writeFile(t, dst, []byte("old"), 0o644)
	if _, err := CloneFile(src, dst, 0o644); err == nil {
		t.Fatal("CloneFile over an existing file succeeded")
	}
	if got := mustRead(t, dst); string(got) != "old" {
		t.Fatalf("existing destination changed to %q", got)
	}
}

func TestCloneFileIsIndependent(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, src, []byte("original"), 0o644)

	// Changing the source does not change the clone.
	dst1 := filepath.Join(dir, "dst1")
	if _, err := CloneFile(src, dst1, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, src, []byte("overwritten"), 0o644)
	if got := mustRead(t, dst1); string(got) != "original" {
		t.Errorf("clone changed after source overwrite: %q", got)
	}
	f, err := os.OpenFile(src, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("+appended")
	f.Close()
	if got := mustRead(t, dst1); string(got) != "original" {
		t.Errorf("clone changed after source append: %q", got)
	}

	// Changing the clone does not change the source.
	dst2 := filepath.Join(dir, "dst2")
	if _, err := CloneFile(src, dst2, 0o644); err != nil {
		t.Fatal(err)
	}
	want := string(mustRead(t, src))
	writeFile(t, dst2, []byte("clone overwritten"), 0o644)
	if got := mustRead(t, src); string(got) != want {
		t.Errorf("source changed after clone overwrite: %q", got)
	}
	f, err = os.OpenFile(dst2, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("+appended")
	f.Close()
	if got := mustRead(t, src); string(got) != want {
		t.Errorf("source changed after clone append: %q", got)
	}
	// In-place write in the middle of the clone (no truncation).
	f, err = os.OpenFile(dst2, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte("XX"), 2)
	f.Close()
	if got := mustRead(t, src); string(got) != want {
		t.Errorf("source changed after in-place write to clone: %q", got)
	}
}

func TestMarkUnreadThenReadIsAccessed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	writeFile(t, p, []byte("data"), 0o644)
	markUnread(t, p)
	if WasAccessed(lstat(t, p)) {
		t.Fatal("file accessed right after MarkUnread")
	}
	mustRead(t, p)
	if !WasAccessed(lstat(t, p)) {
		t.Fatal("os.ReadFile not detected")
	}
}

func TestMarkUnreadThenStatIsNotAccessed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	writeFile(t, p, []byte("data"), 0o644)
	markUnread(t, p)
	if _, err := os.Lstat(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	if WasAccessed(lstat(t, p)) {
		t.Fatal("stat counted as a read")
	}
}

func TestMarkUnreadEmptyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty")
	writeFile(t, p, nil, 0o644)
	markUnread(t, p)
	mustRead(t, p)
	if !WasAccessed(lstat(t, p)) {
		t.Fatal("reading an empty file not detected")
	}
}

func TestMarkUnreadDirectory(t *testing.T) {
	d := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d, "x"), nil, 0o644)
	markUnread(t, d)
	if _, err := os.Stat(filepath.Join(d, "x")); err != nil {
		t.Fatal(err)
	}
	if WasAccessed(lstat(t, d)) {
		t.Fatal("looking up a child counted as listing")
	}
	if _, err := os.ReadDir(d); err != nil {
		t.Fatal(err)
	}
	if !WasAccessed(lstat(t, d)) {
		t.Fatal("os.ReadDir not detected")
	}
}

func TestMarkUnreadSymlinkDoesNotFollow(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	writeFile(t, target, []byte("t"), 0o644)
	targetAtime := time.Unix(1600000000, 0)
	targetMtime := time.Unix(1600000100, 0)
	if err := os.Chtimes(target, targetAtime, targetMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	if err := MarkUnread(link, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	lfi := lstat(t, link)
	if lfi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("link is no longer a symlink")
	}
	if !Atime(lfi).Equal(Sentinel) {
		t.Errorf("link atime %v, want sentinel", Atime(lfi))
	}
	if !lfi.ModTime().Equal(time.Unix(1700000000, 0)) {
		t.Errorf("link mtime %v not set", lfi.ModTime())
	}
	tfi := lstat(t, target)
	if !Atime(tfi).Equal(targetAtime) {
		t.Errorf("target atime changed to %v", Atime(tfi))
	}
	if !tfi.ModTime().Equal(targetMtime) {
		t.Errorf("target mtime changed to %v", tfi.ModTime())
	}
}

func TestMarkUnreadMtimeClamp(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	writeFile(t, p, []byte("x"), 0o644)

	old := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := MarkUnread(p, old); err != nil {
		t.Fatal(err)
	}
	if got := lstat(t, p).ModTime(); !got.Equal(MinMtime) {
		t.Errorf("old mtime: got %v, want MinMtime %v", got, MinMtime)
	}
	// Exactly the sentinel is older than MinMtime too.
	if err := MarkUnread(p, Sentinel); err != nil {
		t.Fatal(err)
	}
	if got := lstat(t, p).ModTime(); !got.Equal(MinMtime) {
		t.Errorf("sentinel mtime: got %v, want MinMtime %v", got, MinMtime)
	}

	recent := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	if err := MarkUnread(p, recent); err != nil {
		t.Fatal(err)
	}
	fi := lstat(t, p)
	if got := fi.ModTime(); !got.Equal(recent) {
		t.Errorf("recent mtime: got %v, want %v exactly", got, recent)
	}
	if !Atime(fi).Equal(Sentinel) {
		t.Errorf("atime %v, want sentinel", Atime(fi))
	}
	if !Sentinel.Before(MinMtime) {
		t.Error("sentinel must be older than MinMtime")
	}
}

func TestCloneOfUnreadFileStartsUnread(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	writeFile(t, src, []byte("content"), 0o644)
	mtime := time.Date(2023, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := MarkUnread(src, mtime); err != nil {
		t.Fatal(err)
	}
	inherited, err := CloneFile(src, dst, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fi := lstat(t, dst)
	unread := !WasAccessed(fi)
	t.Logf("%s: inherited=%v clone starts unread=%v clone atime=%v mtime=%v", runtime.GOOS, inherited, unread, Atime(fi), fi.ModTime())
	if inherited != unread {
		t.Errorf("CloneFile reported inherited=%v but clone unread=%v", inherited, unread)
	}
	if runtime.GOOS == "darwin" {
		if !inherited || !unread {
			t.Errorf("on APFS the clone should inherit the sentinel (inherited=%v unread=%v)", inherited, unread)
		}
		if !fi.ModTime().Equal(mtime) {
			t.Errorf("clone mtime %v, want inherited %v", fi.ModTime(), mtime)
		}
	}
	// Cloning must not count as reading the source.
	if WasAccessed(lstat(t, src)) {
		t.Errorf("cloning moved the source's access time")
	}
	// The clone then detects a read like any other file.
	mustRead(t, dst)
	if !WasAccessed(lstat(t, dst)) {
		t.Error("read of the clone not detected")
	}
	if WasAccessed(lstat(t, src)) {
		t.Error("reading the clone moved the source's access time")
	}
}
