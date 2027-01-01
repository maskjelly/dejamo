//go:build unix

package trust

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// checkRefusal asserts err refuses path, names it and says how to fix it.
func checkRefusal(t *testing.T, err error, path, why string) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted")
	}
	msg := err.Error()
	for _, want := range []string{path, why, "chmod 600 " + path} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not contain %q", msg, want)
		}
	}
}

func TestLoadKeyRefusesLooseMode(t *testing.T) {
	k := mustKey(t)
	for _, perm := range []os.FileMode{0o640, 0o604, 0o620, 0o602, 0o660, 0o644, 0o666, 0o610, 0o601, 0o677} {
		path := filepath.Join(t.TempDir(), "key.json")
		if err := k.Save(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		_, err := LoadKey(path)
		checkRefusal(t, err, path, "has mode")
		_, err = LoadOrCreateKey(path)
		checkRefusal(t, err, path, "has mode")
		// Not repaired, not replaced.
		fi, _ := os.Stat(path)
		after, _ := os.ReadFile(path)
		if fi.Mode().Perm() != perm || !bytes.Equal(before, after) {
			t.Fatalf("mode %o: file changed to %o", perm, fi.Mode().Perm())
		}
	}
}

func TestLoadKeyAcceptsPrivateModes(t *testing.T) {
	k := mustKey(t)
	for _, perm := range []os.FileMode{0o600, 0o400, 0o700} {
		path := filepath.Join(t.TempDir(), "key.json")
		if err := k.Save(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
		got, err := LoadKey(path)
		if err != nil {
			t.Fatalf("mode %o: %v", perm, err)
		}
		if got.ID != k.ID {
			t.Fatalf("mode %o: wrong key", perm)
		}
	}
}

func TestLoadKeyRefusesSymlink(t *testing.T) {
	k := mustKey(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	if err := k.Save(target); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "key.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err := LoadKey(link)
	checkRefusal(t, err, link, "symbolic link")
	_, err = LoadOrCreateKey(link)
	checkRefusal(t, err, link, "symbolic link")

	// A dangling link is refused too, not treated as missing and replaced.
	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "nothing"), dangling); err != nil {
		t.Fatal(err)
	}
	_, err = LoadOrCreateKey(dangling)
	checkRefusal(t, err, dangling, "symbolic link")
	if _, err := os.Lstat(filepath.Join(dir, "nothing")); !os.IsNotExist(err) {
		t.Fatal("a key was created through the dangling link")
	}
}

func TestLoadKeyRefusesNonRegular(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := LoadKey(sub)
	checkRefusal(t, err, sub, "not a regular file")
	_, err = LoadOrCreateKey(sub)
	checkRefusal(t, err, sub, "not a regular file")

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Must return at once, not block waiting for a writer.
	_, err = LoadKey(fifo)
	checkRefusal(t, err, fifo, "not a regular file")
}

func TestLoadKeyRefusesOtherOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: no root-owned file is someone else's")
	}
	// A regular file this user does not own; its content is not a key, but
	// the owner check comes first.
	var path string
	for _, p := range []string{"/etc/hosts", "/etc/passwd", "/etc/group"} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			path = p
			break
		}
	}
	if path == "" {
		t.Skip("no regular file owned by another user found")
	}
	_, err := LoadKey(path)
	checkRefusal(t, err, path, "not by the current user")
	if !strings.Contains(err.Error(), "owned by you") {
		t.Fatalf("error %q does not say to use a file owned by the user", err)
	}
}

func TestLoadOrCreateKeyModes(t *testing.T) {
	// New directories are 0700 and the key is 0600.
	root := t.TempDir()
	path := filepath.Join(root, "a", "b", "key.json")
	if _, err := LoadOrCreateKey(path); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(root, "a"), filepath.Join(root, "a", "b")} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %o, want 700", d, fi.Mode().Perm())
		}
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want regular 0600", fi.Mode())
	}

	// An existing directory keeps its mode.
	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(filepath.Join(shared, "key.json")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(shared); fi.Mode().Perm() != 0o755 {
		t.Errorf("existing directory changed to %o", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(shared, "key.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %o, want 600", fi.Mode().Perm())
	}
}
