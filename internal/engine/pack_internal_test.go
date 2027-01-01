package engine

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func needZstd(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("the zstd program is not installed")
	}
}

func tempReal(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPackRoundTripKeepsWhatAnInstallationIsMadeOf(t *testing.T) {
	needZstd(t)
	src := tempReal(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "repo/node_modules/.store/pkg@1/bin"), 0o755))
	must(os.MkdirAll(filepath.Join(src, "repo/node_modules/empty"), 0o755))
	must(os.MkdirAll(filepath.Join(src, "repo/node_modules/locked"), 0o755))
	must(os.WriteFile(filepath.Join(src, "repo/node_modules/.store/pkg@1/index.js"), []byte("module.exports = 1\n"), 0o644))
	must(os.WriteFile(filepath.Join(src, "repo/node_modules/.store/pkg@1/bin/cli"), []byte("#!/bin/sh\necho hi\n"), 0o755))
	must(os.WriteFile(filepath.Join(src, "repo/node_modules/.store/pkg@1/empty"), nil, 0o600))
	must(os.WriteFile(filepath.Join(src, "repo/node_modules/locked/inner"), []byte("x"), 0o444))
	must(os.WriteFile(filepath.Join(src, "repo/package.json"), []byte("{}\n"), 0o644))
	big := bytes.Repeat([]byte("0123456789abcdef"), 200_000) // 3.2 MB, more than one buffer
	must(os.WriteFile(filepath.Join(src, "repo/node_modules/.store/pkg@1/big.bin"), big, 0o644))
	must(os.Symlink(".store/pkg@1", filepath.Join(src, "repo/node_modules/pkg")))
	must(os.Symlink("/nonexistent/absolute", filepath.Join(src, "repo/node_modules/dangling")))
	must(os.Link(filepath.Join(src, "repo/node_modules/.store/pkg@1/index.js"), filepath.Join(src, "repo/node_modules/.store/pkg@1/same.js")))
	old := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	must(os.Chtimes(filepath.Join(src, "repo/node_modules/.store/pkg@1/bin/cli"), old, old))
	must(os.Chtimes(filepath.Join(src, "repo/node_modules/empty"), old, old))
	must(os.Chmod(filepath.Join(src, "repo/node_modules/locked"), 0o555))
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "repo/node_modules/locked"), 0o755) })

	archive := filepath.Join(tempReal(t), "env.tar.zst")
	sum, size, err := writePack(src, archive)
	must(err)
	fi, err := os.Stat(archive)
	must(err)
	if size != fi.Size() || len(sum) != 64 {
		t.Fatalf("writePack reported size %d and digest %q for a file of %d bytes", size, sum, fi.Size())
	}
	// The same tree packs to the same bytes: nothing of the moment or the
	// machine goes into an archive.
	again := filepath.Join(tempReal(t), "again.tar.zst")
	sum2, _, err := writePack(src, again)
	must(err)
	if sum2 != sum {
		t.Errorf("packing the same tree twice gave different archives")
	}

	dst := filepath.Join(tempReal(t), "out")
	f, err := os.Open(archive)
	must(err)
	defer f.Close()
	must(readPack(f, dst))
	t.Cleanup(func() { os.Chmod(filepath.Join(dst, "repo/node_modules/locked"), 0o755) })

	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dst, rel))
		must(err)
		return string(b)
	}
	if read("repo/node_modules/pkg/index.js") != "module.exports = 1\n" {
		t.Errorf("file content lost behind the symbolic link")
	}
	if read("repo/node_modules/.store/pkg@1/big.bin") != string(big) {
		t.Errorf("large file content differs")
	}
	mode := func(rel string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(dst, rel))
		must(err)
		return fi.Mode()
	}
	for rel, want := range map[string]os.FileMode{
		"repo/node_modules/.store/pkg@1/bin/cli":  0o755,
		"repo/node_modules/.store/pkg@1/index.js": 0o644,
		"repo/node_modules/.store/pkg@1/empty":    0o600,
		"repo/node_modules/locked/inner":          0o444,
		"repo/node_modules/locked":                0o555 | os.ModeDir,
		"repo/node_modules/empty":                 0o755 | os.ModeDir,
	} {
		if got := mode(rel); got != want {
			t.Errorf("%s: mode %v, want %v", rel, got, want)
		}
	}
	if target, _ := os.Readlink(filepath.Join(dst, "repo/node_modules/pkg")); target != ".store/pkg@1" {
		t.Errorf("relative link target = %q", target)
	}
	if target, _ := os.Readlink(filepath.Join(dst, "repo/node_modules/dangling")); target != "/nonexistent/absolute" {
		t.Errorf("absolute link target = %q", target)
	}
	a, err := os.Stat(filepath.Join(dst, "repo/node_modules/.store/pkg@1/index.js"))
	must(err)
	b, err := os.Stat(filepath.Join(dst, "repo/node_modules/.store/pkg@1/same.js"))
	must(err)
	if !os.SameFile(a, b) || a.Sys().(*syscall.Stat_t).Nlink != 2 {
		t.Errorf("hard-linked files came back as separate files")
	}
	for _, rel := range []string{"repo/node_modules/.store/pkg@1/bin/cli", "repo/node_modules/empty"} {
		fi, err := os.Stat(filepath.Join(dst, rel))
		must(err)
		if !fi.ModTime().Equal(old) {
			t.Errorf("%s: modification time %v, want %v", rel, fi.ModTime(), old)
		}
	}
}

// An archive is only unpacked after its digest was checked against a signed
// record. Unpacking still refuses to leave its directory, whatever the
// archive holds.
func TestUnpackingNeverLeavesItsDirectory(t *testing.T) {
	outside := tempReal(t)
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	type entry struct {
		hdr  tar.Header
		body string
	}
	cases := map[string][]entry{
		"a parent directory in a name": {{tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "x"}},
		"a name that climbs out later": {{tar.Header{Name: "a/../../escape", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "x"}},
		"an absolute name":             {{tar.Header{Name: filepath.Join(outside, "escape"), Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "x"}},
		"a file written through a link that points outside": {
			{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: outside}, ""},
			{tar.Header{Name: "link/escape", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "x"},
		},
		"a directory made through a link that points outside": {
			{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: outside}, ""},
			{tar.Header{Name: "link/sub/", Typeflag: tar.TypeDir, Mode: 0o755}, ""},
		},
		"a hard link to a file outside": {
			{tar.Header{Name: "grab", Typeflag: tar.TypeLink, Linkname: victim}, ""},
		},
		"a hard link through a link that points outside": {
			{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: outside}, ""},
			{tar.Header{Name: "grab", Typeflag: tar.TypeLink, Linkname: "link/victim"}, ""},
		},
		"an existing file replaced": {
			{tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "1"},
			{tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}, "2"},
		},
		"a device":        {{tar.Header{Name: "dev", Typeflag: tar.TypeChar, Mode: 0o666}, ""}},
		"the root itself": {{tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o777}, ""}},
	}
	for name, entries := range cases {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, en := range entries {
			h := en.hdr
			h.Format = tar.FormatPAX
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatalf("%s: building the archive: %v", name, err)
			}
			if _, err := tw.Write([]byte(en.body)); err != nil {
				t.Fatalf("%s: building the archive: %v", name, err)
			}
		}
		tw.Close()
		root := filepath.Join(tempReal(t), "env")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		dir, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		err = readTar(&buf, dir)
		dir.Close()
		if err == nil {
			t.Errorf("%s: unpacked without an error", name)
		}
		left, _ := os.ReadDir(outside)
		if len(left) != 1 {
			var names []string
			for _, l := range left {
				names = append(names, l.Name())
			}
			t.Errorf("%s: wrote outside its directory: %s", name, strings.Join(names, ", "))
		}
		if b, _ := os.ReadFile(victim); string(b) != "untouched" {
			t.Errorf("%s: changed a file outside its directory", name)
		}
	}
}
