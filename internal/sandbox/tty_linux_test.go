//go:build linux

package sandbox

import (
	"fmt"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	testHelpers["tiocsti"] = helperTIOCSTI
}

// testRunners are the runners this machine has: the view runner, and the
// namespace runner (skipped where namespaces are missing, see nsOrSkip).
func testRunners(t *testing.T) []namedRunner {
	return []namedRunner{{"view", viewRunner{}}, {"ns", nsOrSkip(t)}}
}

// TIOCSTI and TIOCLINUX fail with EPERM in the sandbox on every
// descriptor, and the kernel alone would answer otherwise.
func TestNSTerminalIoctls(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	sh := `"$T" "$H" tiocsti`
	got := parseResults(t, mustRun(t, r, helperSpec(t, tk, sh)))
	noSeccomp(t)
	native := parseResults(t, mustRun(t, r, helperSpec(t, tk, sh)))
	if len(got) < 12 {
		t.Fatalf("short output %q", got)
	}
	for k, v := range got {
		if v != "EPERM" {
			t.Errorf("%s: %s, want EPERM", k, v)
		}
		if native[k] == v {
			t.Errorf("%s: %s without the filter too: the test does not show the filter at work", k, v)
		}
		t.Logf("%-22s filtered %-6s unfiltered %s", k, v, native[k])
	}
}

// helperTIOCSTI issues TIOCSTI and TIOCLINUX on the standard streams, a
// pipe, /dev/null and an invalid descriptor.
func helperTIOCSTI([]string) int {
	fds := map[string]int{"0": 0, "1": 1, "2": 2, "-1": -1}
	if fd, err := unix.Open("/dev/null", unix.O_RDWR|unix.O_CLOEXEC, 0); err == nil {
		fds["devnull"] = fd
	}
	var p [2]int
	if unix.Pipe2(p[:], unix.O_CLOEXEC) == nil {
		fds["pipe"] = p[1]
	}
	c := byte('x')
	for name, fd := range fds {
		for _, req := range []struct {
			name string
			nr   uintptr
		}{{"TIOCSTI", unix.TIOCSTI}, {"TIOCLINUX", unix.TIOCLINUX}} {
			_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req.nr, uintptr(unsafe.Pointer(&c)))
			fmt.Fprintf(os.Stdout, "%s(fd=%s) %s\n", req.name, name, errnoName(e))
		}
	}
	return 0
}
