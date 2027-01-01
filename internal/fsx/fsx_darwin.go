//go:build darwin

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
	return time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec)
}

// Ctime returns the status change time recorded for fi. The kernel sets it
// whenever the file's content or metadata changes, timestamps included, and
// no system call can set it to a chosen value.
func Ctime(fi os.FileInfo) time.Time {
	st := fi.Sys().(*syscall.Stat_t)
	return time.Unix(st.Ctimespec.Sec, st.Ctimespec.Nsec)
}

// Identify returns the device and inode numbers of the file fi describes.
func Identify(fi os.FileInfo) ID {
	st := fi.Sys().(*syscall.Stat_t)
	return ID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
}

// CanClone reports whether the file system can make dst a copy of src that
// shares its storage. dst must not exist; it is left behind when that worked.
func CanClone(src, dst string) bool {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) == nil
}

// CloneFile makes dst a private copy of the regular file src. On APFS the
// copy shares storage with src until one of them is written, and it inherits
// src's timestamps. It reports whether timestamps were inherited.
func CloneFile(src, dst string, perm os.FileMode) (inherited bool, err error) {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err == nil {
		return true, nil
	}
	return false, copyFile(src, dst, perm)
}

// TreeClones says whether CloneTree can work on this operating system.
const TreeClones = true

// CloneTree makes dst a private copy of the directory tree src in one call.
// On APFS that costs a few microseconds per file, more than ten times less
// than creating the files one by one, and every copy keeps its original's
// timestamps. dst must not exist.
func CloneTree(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return &os.PathError{Op: "clonefile", Path: dst, Err: err}
	}
	return nil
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

// copyFile copies src to dst with the given permissions. It is the fallback
// when the filesystem cannot clone.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}
