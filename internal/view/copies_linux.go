package view

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/maskjelly/dejamo/internal/fsx"
)

// copiesHideReads reports whether, on the file system holding dir, a file
// can be copied without its access time moving. Two ways of copying do that
// on some file systems: copy_file_range(2), which cat, cp, Go's io.Copy and
// others use whenever both ends are files, and the FICLONE ioctl behind
// cp --reflink. On XFS and Btrfs both share blocks without reading them, and
// overlayfs (the root file system of most containers) does not pass the
// access on. ext4 and tmpfs read the data, so the access time moves.
//
// The Linux sandbox's system call filter makes both calls fail, and every
// tool then falls back to reading. Without the filter nothing stops them.
func copiesHideReads(dir string) bool {
	tmp, err := os.MkdirTemp(dir, ".probe-copy-")
	if err != nil {
		return true // cannot tell, so assume the worst
	}
	defer os.RemoveAll(tmp)
	hidden := func(copy func(in, out *os.File) error) bool {
		src, dst := filepath.Join(tmp, "src"), filepath.Join(tmp, "dst")
		os.Remove(src)
		os.Remove(dst)
		if os.WriteFile(src, make([]byte, 8192), 0o644) != nil {
			return true
		}
		fi, err := os.Lstat(src)
		if err != nil || fsx.MarkUnread(src, fi.ModTime()) != nil {
			return true
		}
		in, err := os.Open(src)
		if err != nil {
			return true
		}
		defer in.Close()
		out, err := os.Create(dst)
		if err != nil {
			return true
		}
		defer out.Close()
		if copy(in, out) != nil {
			return false // the call does not work here: tools fall back to reading
		}
		fi, err = os.Lstat(src)
		return err != nil || !fsx.WasAccessed(fi)
	}
	// os.Open already moved nothing: opening is not reading. The copy must.
	rangeCopy := func(in, out *os.File) error {
		n, err := unix.CopyFileRange(int(in.Fd()), nil, int(out.Fd()), nil, 8192, 0)
		if err == nil && n == 0 {
			return unix.EIO
		}
		return err
	}
	clone := func(in, out *os.File) error {
		return unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	}
	return hidden(rangeCopy) || hidden(clone)
}
