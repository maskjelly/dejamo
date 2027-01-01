//go:build linux

package fsx

import (
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Atime returns the access time recorded for fi.
func Atime(fi os.FileInfo) time.Time {
	st := fi.Sys().(*syscall.Stat_t)
	return time.Unix(int64(st.Atim.Sec), int64(st.Atim.Nsec))
}

// Ctime returns the status change time recorded for fi. The kernel sets it
// whenever the file's content or metadata changes, timestamps included, and
// no system call can set it to a chosen value.
func Ctime(fi os.FileInfo) time.Time {
	st := fi.Sys().(*syscall.Stat_t)
	return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
}

// Identify returns the device and inode numbers of the file fi describes.
func Identify(fi os.FileInfo) ID {
	st := fi.Sys().(*syscall.Stat_t)
	return ID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
}

// CanClone reports whether the file system can make dst a copy of src that
// shares its storage. dst must not exist; it is left behind when that worked.
func CanClone(src, dst string) bool {
	in, err := os.Open(src)
	if err != nil {
		return false
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	defer out.Close()
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) == nil
}

// CloneFile makes dst a private copy of the regular file src. It shares
// storage with src where the filesystem can (btrfs, XFS) and copies
// otherwise. The copy never inherits src's timestamps.
//
// src is opened with O_NOATIME where the caller owns it, so that neither
// cloning nor the fallback copy counts as reading the source.
func CloneFile(src, dst string, perm os.FileMode) (inherited bool, err error) {
	in, err := openNoatime(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return false, err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err == nil {
		return false, out.Close()
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return false, err
	}
	return false, out.Close()
}

// TreeClones says whether CloneTree can work on this operating system.
const TreeClones = false

// CloneTree is not available on Linux: no file system there copies a
// directory tree in one call.
func CloneTree(src, dst string) error { return ErrNoTreeClone }

// openNoatime opens path for reading without updating its access time when
// the kernel allows it (the caller owns the file), and normally otherwise.
func openNoatime(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOATIME, 0)
	if err == unix.EPERM {
		return os.Open(path)
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// MarkUnread sets path's access time to the sentinel and its modification
// time to mtime. It does not follow symlinks.
func MarkUnread(path string, mtime time.Time) error {
	if mtime.Before(MinMtime) {
		mtime = MinMtime
	}
	ts := []unix.Timespec{
		unix.NsecToTimespec(Sentinel.UnixNano()),
		unix.NsecToTimespec(mtime.UnixNano()),
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW)
}
