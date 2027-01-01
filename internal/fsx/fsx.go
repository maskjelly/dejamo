// Package fsx holds the filesystem primitives dejamo's views are built from:
// copy-on-write file clones and access-time bookkeeping.
package fsx

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"time"
)

// ErrNoTreeClone is returned by CloneTree where a directory tree cannot be
// copied in one call.
var ErrNoTreeClone = errors.New("this file system cannot clone a directory tree")

// Sentinel is the access time dejamo stamps on every file of a view before a
// task runs. A file whose access time differs afterwards was read. The value
// is far in the past so that both Linux "relatime" and APFS update it on the
// first read: each updates an access time that is older than the file's
// modification time.
var Sentinel = time.Unix(946684800, 0) // 2000-01-01T00:00:00Z

// MinMtime is the oldest modification time a view file may keep. Files that
// are older get this time, so the sentinel always stays older than them.
var MinMtime = Sentinel.Add(24 * time.Hour)

// WasAccessed reports whether the file described by fi has been read since
// MarkUnread was applied to it.
func WasAccessed(fi os.FileInfo) bool {
	return Atime(fi).Unix() != Sentinel.Unix()
}

// ID names one file on one device: its device and inode numbers. A path can
// be made to point at a different file (by renaming, or by a symlink in
// place of a directory); the ID of what is found there tells whether it is
// still the same file. The zero ID matches no file.
type ID struct {
	Dev, Ino uint64
}

// Workers is how many goroutines create, clone or stamp files at once.
//
// On APFS these operations barely run side by side: a further thread mostly
// waits for the others, and it waits spinning. Measured on 5,665 files,
// sixteen threads took as long as two and burned seven times the processor
// time, which the tasks of the run could have used. Linux file systems
// scale, so there the work is spread over the processors.
var Workers = defaultWorkers()

func defaultWorkers() int {
	if s := os.Getenv("DEJAMO_FS_WORKERS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	if runtime.GOOS == "darwin" {
		return 2
	}
	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	return n
}
