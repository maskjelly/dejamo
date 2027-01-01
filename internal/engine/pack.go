package engine

import (
	"archive/tar"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

// Packed environments.
//
// Installing dependencies is often the slowest part of a job that has work
// to do, and a CI job starts with nothing installed. The usual answer is a
// cache. But a cache is storage that other jobs of the same repository can
// write to, a pull request's jobs included, and a package manager does not
// check again what it finds in its own store. Handing a cache to the job
// that signs results would let whoever filled the cache decide what those
// results are about.
//
// So dejamo never trusts a cache, and uses one all the same. After the setup
// command has run, the prepared environment is packed into one archive and a
// signed record says: these inputs produced an archive with this digest. The
// archive may then travel through any cache. A later job uses it only if its
// digest is the one named by a record the stage trusts, the same trust a
// check's result needs. Anything else in the cache is ignored and setup runs.

// packFormat names the archive format in records and file names: a tar
// stream compressed by the zstd program.
const packFormat = "tar.zst"

// PackInfo says what happened to the packed environment in a run.
type PackInfo struct {
	Action string // "restored": an archive replaced the setup command; "created": this run packed what setup installed
	Path   string
	Bytes  int64
	Took   time.Duration
}

// packPath is where the archive for an environment lives in the cache
// directory.
func packPath(cacheDir, envID string) string {
	return filepath.Join(cacheDir, envID+"."+packFormat)
}

// errNoZstd says that archives cannot be made or read on this machine.
var errNoZstd = errors.New("the zstd program is not installed")

func zstdPath() (string, error) {
	p, err := exec.LookPath("zstd")
	if err != nil {
		return "", errNoZstd
	}
	return p, nil
}

// writePack archives the directory tree at root into the file dst and
// returns the archive's SHA-256 and size. Entries are written in a fixed
// order with their permissions and modification times; owners are left out.
// Files that share storage through hard links are stored once.
func writePack(root, dst string) (sum string, size int64, err error) {
	zstd, err := zstdPath()
	if err != nil {
		return "", 0, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(dst)
		}
	}()
	h := sha256.New()
	counter := &countWriter{}
	cmd := exec.Command(zstd, "-q", "-T0", "-3", "-c")
	cmd.Stdout = io.MultiWriter(out, h, counter)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", 0, err
	}
	if err := cmd.Start(); err != nil {
		return "", 0, err
	}
	buffered := bufio.NewWriterSize(in, 1<<20)
	werr := writeTar(root, buffered)
	if werr == nil {
		werr = buffered.Flush()
	}
	in.Close()
	if err := cmd.Wait(); err != nil && werr == nil {
		werr = fmt.Errorf("zstd: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if werr != nil {
		return "", 0, werr
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), counter.n, nil
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

func writeTar(root string, w io.Writer) error {
	tw := tar.NewWriter(w)
	type inode struct{ dev, ino uint64 }
	linked := map[inode]string{}
	buf := make([]byte, 1<<20)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr := &tar.Header{Format: tar.FormatPAX, Name: name, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}
		switch {
		case info.IsDir():
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			return tw.WriteHeader(hdr)
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = target
			return tw.WriteHeader(hdr)
		case info.Mode().IsRegular():
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				id := inode{uint64(st.Dev), uint64(st.Ino)}
				if first, seen := linked[id]; seen {
					hdr.Typeflag = tar.TypeLink
					hdr.Linkname = first
					return tw.WriteHeader(hdr)
				}
				linked[id] = name
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			// Exactly the size the header promised: a file that is still
			// being written would otherwise corrupt the archive.
			if n, err := io.CopyBuffer(tw, io.LimitReader(f, hdr.Size), buf); err != nil {
				return err
			} else if n != hdr.Size {
				return fmt.Errorf("%s changed while it was being packed", name)
			}
			return nil
		}
		// Sockets, pipes and devices are not part of an installation.
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// readPack unpacks an archive written by writePack from src into the new
// directory root. Nothing in the archive can make it write outside root:
// every entry is created through a handle on root that refuses to leave it.
// src is read from its current offset, so a caller can check its digest
// first and unpack the very bytes it checked.
func readPack(src *os.File, root string) (err error) {
	zstd, err := zstdPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	cmd := exec.Command(zstd, "-q", "-d", "-c")
	cmd.Stdin = src
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	uerr := readTar(bufio.NewReaderSize(out, 1<<20), dir)
	if uerr != nil {
		io.Copy(io.Discard, out) // let zstd finish instead of blocking on a full pipe
	}
	if err := cmd.Wait(); err != nil && uerr == nil {
		uerr = fmt.Errorf("zstd: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return uerr
}

func readTar(r io.Reader, dir *os.Root) error {
	tr := tar.NewReader(r)
	type dirMeta struct {
		name string
		mode fs.FileMode
		mod  time.Time
	}
	var dirs []dirMeta
	buf := make([]byte, 1<<20)
	clean := func(name string) (string, error) {
		c := path.Clean(name)
		if c == "." || c == ".." || path.IsAbs(c) || strings.HasPrefix(c, "../") || strings.ContainsRune(name, 0) {
			return "", fmt.Errorf("archive entry %q is not a path inside the environment", name)
		}
		return filepath.FromSlash(c), nil
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := clean(hdr.Name)
		if err != nil {
			return err
		}
		mode := fs.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			// Writable while it is being filled; its own mode comes last.
			if err := dir.MkdirAll(name, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMeta{name, mode, hdr.ModTime})
		case tar.TypeReg:
			f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			if _, err := io.CopyBuffer(f, tr, buf); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			// The mode given at creation passes through the umask.
			if err := dir.Chmod(name, mode); err != nil {
				return err
			}
			if err := dir.Chtimes(name, hdr.ModTime, hdr.ModTime); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := dir.Symlink(hdr.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			first, err := clean(hdr.Linkname)
			if err != nil {
				return err
			}
			if err := dir.Link(first, name); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q has a kind an environment never holds", hdr.Name)
		}
	}
	// Deepest first, so that a directory's time is not moved again by the
	// entries created inside it, and a read-only directory can still be filled.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i].name) > len(dirs[j].name) })
	for _, d := range dirs {
		if err := dir.Chmod(d.name, d.mode); err != nil {
			return err
		}
		if err := dir.Chtimes(d.name, d.mod, d.mod); err != nil {
			return err
		}
	}
	return nil
}

// packManifest is the manifest of every record about a packed environment.
// Such a record depends on no files beyond the ones its key stands for.
func packManifest() record.Manifest {
	return record.Manifest{Tracker: "none", Files: [][3]string{}, Dirs: [][2]string{}}
}

// packRecord reads the record stored under name for the environment key l1,
// or nil when it is not a record that names an archive.
func (e *engine) packRecord(l1 string, name record.Name) *record.Record {
	rec := e.load(l1, name)
	if rec == nil || rec.Pack == nil || rec.Pack.Format != packFormat || rec.Result.Exit != 0 || !isDigest(rec.Pack.SHA256) {
		return nil
	}
	return rec
}

func isDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// trustedPack reports whether a record that this stage trusts names an
// archive with the digest sum for the environment key l1. When none does it
// says why, for the user. A record's name says which archive it is about, so
// only records about this one are read.
func (e *engine) trustedPack(l1, sum string) (bool, string) {
	listed, err := e.store.List(l1)
	if err != nil {
		return false, "the record store could not be read: " + err.Error()
	}
	claim := record.ClaimOf(l1, packManifest(), &record.Pack{SHA256: sum})
	others, refused, tried := false, "", 0
	_, names := sortNames(listed)
	for _, name := range names {
		if name.Claim != claim {
			others = true
			continue
		}
		if tried++; tried > maxCandidates {
			break
		}
		rec := e.packRecord(l1, name)
		if rec == nil || rec.Pack.SHA256 != sum {
			continue
		}
		if _, why := e.trusted(rec); why != "" {
			if refused == "" {
				refused = why // of the newest
			}
			continue
		}
		return true, ""
	}
	switch {
	case refused != "":
		return false, "the record that names it is not trusted here: " + refused
	case others:
		return false, "its digest is not the one a record names"
	}
	return false, "no record names an archive for this environment"
}

// trustedPacks returns the digests of the archives that records trusted at
// this stage name for the environment key l1, newest first and at most
// three. A job reads them before it has an archive, to know which to fetch.
func (e *engine) trustedPacks(l1 string) []string {
	listed, err := e.store.List(l1)
	if err != nil {
		e.warn("store: " + err.Error())
	}
	sums := []string{}
	_, names := sortNames(listed)
	for read, name := range names {
		if len(sums) == 3 || read == 12 {
			break
		}
		rec := e.packRecord(l1, name)
		if rec == nil || contains(sums, rec.Pack.SHA256) {
			continue
		}
		if _, why := e.trusted(rec); why == "" {
			sums = append(sums, rec.Pack.SHA256)
		}
	}
	return sums
}

// restorePack fills the environment directory envDir from the archive in the
// cache, if there is one and a trusted record vouches for its digest. It
// reports whether the environment is now in place.
func (e *engine) restorePack(l1, id, envDir string) bool {
	file := packPath(e.o.EnvCache, id)
	src, err := os.Open(file)
	if err != nil {
		return false // nothing cached, the usual case for a new lockfile
	}
	defer src.Close()
	start := time.Now()
	h := sha256.New()
	size, err := io.Copy(h, src)
	if err != nil {
		e.warn("the packed environment could not be read, so setup runs: " + err.Error())
		return false
	}
	if ok, why := e.trustedPack(l1, hex.EncodeToString(h.Sum(nil))); !ok {
		e.warn("the packed environment in the cache is not used, so setup runs: " + why)
		return false
	}
	// Unpack the bytes that were just checked, through the same open file.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		e.warn("the packed environment could not be read, so setup runs: " + err.Error())
		return false
	}
	if err := os.RemoveAll(envDir); err != nil {
		e.warn("the packed environment could not be unpacked, so setup runs: " + err.Error())
		return false
	}
	if err := readPack(src, filepath.Join(envDir, "v")); err != nil {
		os.RemoveAll(envDir)
		e.warn("the packed environment could not be unpacked, so setup runs: " + err.Error())
		return false
	}
	e.report.Pack = &PackInfo{Action: "restored", Path: file, Bytes: size, Took: time.Since(start)}
	return true
}

// createPack archives the environment that setup just installed into the
// cache directory and stores a signed record that names the archive.
func (e *engine) createPack(l1, id, envDir string) {
	start := time.Now()
	if err := os.MkdirAll(e.o.EnvCache, 0o755); err != nil {
		e.warn("the environment was not packed: " + err.Error())
		return
	}
	file := packPath(e.o.EnvCache, id)
	tmp, err := os.CreateTemp(e.o.EnvCache, id+".*.tmp")
	if err != nil {
		e.warn("the environment was not packed: " + err.Error())
		return
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	sum, size, err := writePack(filepath.Join(envDir, "v"), tmp.Name())
	if err != nil {
		e.warn("the environment was not packed: " + err.Error())
		return
	}
	rec := &record.Record{
		V:        record.SchemaVersion,
		Task:     "setup",
		L1:       l1,
		Manifest: packManifest(),
		Result:   record.Result{Exit: 0, DurationMs: e.report.SetupMs},
		Executor: record.Executor{Isolation: e.runner.Name(), Platform: e.platform(), Version: e.o.Version, Deps: "setup"},
		Origin:   e.origin(),
		Pack:     &record.Pack{SHA256: sum, Size: size, Format: packFormat},
	}
	sig, err := e.signer.Sign(rec.BodyDigest())
	if err != nil {
		e.warn("the packed environment was not signed, so no later job can use it: " + err.Error())
		return
	}
	rec.Sig = sig
	// The record first: an archive that no record names is of no use to
	// anybody, while a record whose archive never appeared only sends a
	// later job to the setup command, where it would have gone anyway.
	if err := e.store.Put(l1, rec.Name(), rec.Encode()); err != nil {
		e.warn("the packed environment's record was not stored: " + err.Error())
		return
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		e.warn("the environment was not packed: " + err.Error())
		return
	}
	e.report.Pack = &PackInfo{Action: "created", Path: file, Bytes: size, Took: time.Since(start)}
}
