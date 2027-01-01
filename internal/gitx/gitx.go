// Package gitx wraps the few git plumbing commands dejamo needs and computes
// git blob ids without calling git.
package gitx

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Git modes used in snapshots.
const (
	ModeFile    = 0o100644
	ModeExec    = 0o100755
	ModeSymlink = 0o120000
	ModeGitlink = 0o160000
)

// Run executes git in dir and returns stdout. Stderr is folded into the error.
func Run(dir string, args ...string) ([]byte, error) {
	return RunEnv(dir, nil, args...)
}

// RunEnv is Run with extra environment variables.
func RunEnv(dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.Bytes(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out.Bytes(), nil
}

// RunInput is Run with data on stdin.
func RunInput(dir string, env []string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = bytes.NewReader(input)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.Bytes(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out.Bytes(), nil
}

// Root returns the top-level directory of the work tree containing dir, with
// symlinks resolved.
func Root(dir string) (string, error) {
	out, err := Run(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not inside a git work tree: %w", err)
	}
	root := strings.TrimRight(string(out), "\r\n")
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return root, nil
}

// CommonDir returns the absolute path of the repository's common git
// directory, which linked work trees share.
func CommonDir(root string) (string, error) {
	out, err := Run(root, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	d := strings.TrimRight(string(out), "\r\n")
	if !filepath.IsAbs(d) {
		d = filepath.Join(root, d)
	}
	return filepath.Clean(d), nil
}

// ObjectFormat returns "sha1" or "sha256".
func ObjectFormat(root string) string {
	out, err := Run(root, "rev-parse", "--show-object-format")
	if err != nil {
		return "sha1"
	}
	if f := strings.TrimSpace(string(out)); f == "sha256" {
		return f
	}
	return "sha1"
}

// ListWorktree lists the files of the work tree that git tracks or would
// track: tracked files plus untracked files that no ignore rule excludes.
// Paths are relative to root and unsorted; deleted files may still be listed.
func ListWorktree(root string) ([]string, error) {
	out, err := Run(root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, 1024)
	var paths []string
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) == 0 {
			continue
		}
		s := string(p)
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		paths = append(paths, s)
	}
	return paths, nil
}

// TreeEntry is one blob, symlink or gitlink of a commit's tree.
type TreeEntry struct {
	Path string
	Mode uint32
	ID   string
}

// ListTree lists every entry below rev's tree without needing any blob.
func ListTree(root, rev string) ([]TreeEntry, error) {
	out, err := Run(root, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// <mode> SP <type> SP <id> TAB <path>
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("git ls-tree: unexpected record %q", rec)
		}
		meta := strings.Fields(string(rec[:tab]))
		if len(meta) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected record %q", rec)
		}
		mode, err := strconv.ParseUint(meta[0], 8, 32)
		if err != nil {
			return nil, fmt.Errorf("git ls-tree: bad mode in %q", rec)
		}
		entries = append(entries, TreeEntry{Path: string(rec[tab+1:]), Mode: uint32(mode), ID: meta[2]})
	}
	return entries, nil
}

// ErrNoPath is returned by ReadBlobAt when the path does not exist at rev.
var ErrNoPath = errors.New("path not found at revision")

// ReadBlobAt returns the content of path as stored at rev.
func ReadBlobAt(root, rev, path string) ([]byte, error) {
	out, err := Run(root, "cat-file", "blob", rev+":"+path)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "exists on disk, but not in") || strings.Contains(err.Error(), "Not a valid object name") {
			return nil, ErrNoPath
		}
		return nil, err
	}
	return out, nil
}

// ResolveCommit returns the full id of rev, or "" when it does not resolve.
func ResolveCommit(root, rev string) string {
	out, err := Run(root, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// NewBlobHasher returns a hash that yields the git blob id of size bytes of
// content written to it.
func NewBlobHasher(format string, size int64) hash.Hash {
	var h hash.Hash
	if format == "sha256" {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

// BlobID returns the git blob id of data.
func BlobID(format string, data []byte) string {
	h := NewBlobHasher(format, int64(len(data)))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// BlobIDFile returns the git blob id of a regular file's content.
func BlobIDFile(format, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := NewBlobHasher(format, st.Size())
	n, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	if n != st.Size() {
		return "", fmt.Errorf("%s changed while it was being read", path)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
