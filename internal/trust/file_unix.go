//go:build unix

package trust

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// readPrivateFile reads path, which must be a regular file owned by the
// current user with none of the permission bits in forbidden set. A symbolic
// link at path is refused, not followed. A missing file returns an error for
// which os.IsNotExist is true; a file that fails a check returns a
// *fileProblem.
func readPrivateFile(path string, forbidden os.FileMode) ([]byte, error) {
	// O_NOFOLLOW makes the open itself fail on a symbolic link, so the file
	// checked below is the file read. O_NONBLOCK keeps a FIFO from blocking
	// the open; it is refused as not regular right after.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, &fileProblem{path: path, what: "is a symbolic link", fix: fixReplace}
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, &fileProblem{path: path, what: fmt.Sprintf("is not a regular file (%s)", fi.Mode().Type()), fix: fixReplace}
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if uid := os.Getuid(); int(st.Uid) != uid {
			return nil, &fileProblem{path: path, what: fmt.Sprintf("is owned by uid %d, not by the current user (uid %d)", st.Uid, uid), fix: fixOwner}
		}
	} else {
		return nil, &fileProblem{path: path, what: "has an owner that cannot be determined", fix: fixOwner}
	}
	if perm := fi.Mode().Perm(); perm&forbidden != 0 {
		return nil, &fileProblem{path: path, what: fmt.Sprintf("has mode %04o, which lets other users read or change it", perm), fix: fixMode}
	}
	return io.ReadAll(f)
}
