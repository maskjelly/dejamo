package store

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// catFile reads objects through one long-lived git cat-file --batch process,
// started on first use and restarted when it dies. It must not refer to the
// Git that owns it, so that a cleanup can stop it once the Git is garbage.
type catFile struct {
	dir string

	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (c *catFile) start() error {
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git cat-file --batch: %w", err)
	}
	c.cmd, c.in, c.out = cmd, in, bufio.NewReaderSize(out, 64<<10)
	return nil
}

// stop ends the process, if any. Closing stdin makes git exit; it is killed
// as well in case it is stuck. Caller holds c.mu.
func (c *catFile) stop() {
	if c.cmd == nil {
		return
	}
	c.in.Close()
	c.cmd.Process.Kill()
	c.cmd.Wait()
	c.cmd, c.in, c.out = nil, nil, nil
}

func (c *catFile) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stop()
}

// errMissing is what the process answered for an object it does not have.
var errMissing = errors.New("missing")

// blob returns the contents of the blob named by rev (here <commit>:<path>).
// After an I/O error or a "missing" answer it restarts the process and asks
// once more: a fresh process also sees packs written since the old one
// started.
func (c *catFile) blob(rev string) ([]byte, error) {
	if strings.ContainsAny(rev, "\n\x00") {
		return nil, fmt.Errorf("git cat-file: bad object name %q", rev)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if c.cmd == nil {
			if err = c.start(); err != nil {
				return nil, err
			}
		}
		var b []byte
		b, err = c.request(rev)
		if err == nil {
			return b, nil
		}
		c.stop()
	}
	if errors.Is(err, errMissing) {
		return nil, fmt.Errorf("git cat-file %s: %w", rev, os.ErrNotExist)
	}
	return nil, fmt.Errorf("git cat-file %s: %w", rev, err)
}

// request asks for one object. Any error other than errMissing leaves the
// stream in an unknown state, and errMissing comes back for answers the
// caller may retry; either way the caller stops the process.
func (c *catFile) request(rev string) ([]byte, error) {
	if _, err := io.WriteString(c.in, rev+"\n"); err != nil {
		return nil, err
	}
	header, err := c.out.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimSuffix(header, "\n")
	// <oid> <type> <size>, or <rev> missing / ambiguous / ...
	f := strings.Fields(header)
	if len(f) != 3 || strings.HasPrefix(header, rev+" ") {
		return nil, errMissing
	}
	if f[1] != "blob" {
		// The answer is complete, but restarting is cheap and keeps this
		// simple. Report it as missing: it is not an entry.
		return nil, errMissing
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || size < 0 {
		return nil, fmt.Errorf("bad header %q", header)
	}
	b := make([]byte, size+1)
	if _, err := io.ReadFull(c.out, b); err != nil {
		return nil, err
	}
	if b[size] != '\n' {
		return nil, fmt.Errorf("answer for %s not terminated", rev)
	}
	return b[:size], nil
}
