//go:build !unix

package trust

import (
	"fmt"
	"os"
)

// readPrivateFile is the fallback for systems without Unix ownership and
// permission bits: it refuses symbolic links and anything that is not a
// regular file, and cannot check owner or mode.
func readPrivateFile(path string, _ os.FileMode) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, &fileProblem{path: path, what: "is a symbolic link", fix: fixReplace}
	}
	if !fi.Mode().IsRegular() {
		return nil, &fileProblem{path: path, what: fmt.Sprintf("is not a regular file (%s)", fi.Mode().Type()), fix: fixReplace}
	}
	return os.ReadFile(path)
}
