// Package sandbox runs a task's command inside its view.
//
// Two levels exist. "view" runs the command in the view directory with a
// scrubbed environment: the task sees only its scope because nothing else
// is there, but nothing stops it from reaching outside on purpose. "ns"
// (Linux) adds namespaces: the task gets its own filesystem root holding the
// view at the repository's path and read-only system directories, no
// network unless asked, and no way to reach the process that signs results.
// Only "ns" results are good enough for the ci tier.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Spec describes one command to run.
type Spec struct {
	Name     string   // task instance, for messages
	ViewRoot string   // directory holding the frozen copy of the repository
	RepoRoot string   // path of the real repository
	Cwd      string   // working directory, relative to the repository root
	Shell    string   // command line, run by /bin/sh -c
	Env      []string // the complete environment
	Home     string   // directory to present as HOME; empty keeps the host's
	Tmp      string   // directory to present as the temporary directory
	Mounts   []string // repository-relative dependency directories to expose at the same relative path
	// MountRoot is the directory that holds Mounts: the real repository, or
	// the directory where dejamo's setup installed them. Empty means RepoRoot.
	MountRoot string
	ReadOnly  []string // extra host paths to expose read-only ("ns" only)
	Network   bool     // allow network access ("ns" only; "view" never restricts it)
	Stdout    io.Writer
	Stderr    io.Writer
	Timeout   time.Duration
}

// Result is how the command ended.
type Result struct {
	Exit     int
	Duration time.Duration
	TimedOut bool
}

// Runner runs commands at one isolation level.
type Runner interface {
	// Name is the isolation level recorded in results: "view", "ns", or
	// "ns-nofilter" for namespaces without the system call filter.
	Name() string
	// MirrorsMounts reports whether the caller must link mounts into the
	// view itself. A runner that binds them in place returns false.
	MirrorsMounts() bool
	Run(ctx context.Context, s Spec) (Result, error)
}

// Namespaced reports whether r runs tasks in namespaces, with or without
// the system call filter.
func Namespaced(r Runner) bool { return strings.HasPrefix(r.Name(), "ns") }

// Select returns the runner for mode: "view", "ns", or "auto" for the
// strongest level this machine supports.
func Select(mode string) (Runner, error) {
	switch mode {
	case "", "auto":
		if r, err := newNamespaceRunner(); err == nil {
			return r, nil
		}
		return viewRunner{}, nil
	case "view":
		return viewRunner{}, nil
	case "ns":
		return newNamespaceRunner()
	}
	return nil, fmt.Errorf("unknown isolation %q (want auto, view or ns)", mode)
}

// ErrNoNamespaces is returned when namespace isolation is not available.
var ErrNoNamespaces = errors.New("namespace isolation is not available on this machine")

type viewRunner struct{}

func (viewRunner) Name() string        { return "view" }
func (viewRunner) MirrorsMounts() bool { return true }

func (viewRunner) Run(ctx context.Context, s Spec) (Result, error) {
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	cmd := exec.Command("/bin/sh", "-c", s.Shell)
	cmd.Dir = filepath.Join(s.ViewRoot, filepath.FromSlash(s.Cwd))
	cmd.Env = append(append([]string(nil), s.Env...), "PWD="+cmd.Dir)
	cmd.Stdout = s.Stdout
	cmd.Stderr = s.Stderr
	cmd.Stdin = nil // the null device
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return runAndWait(ctx, cmd)
}

// stopGrace is how long a cancelled command's processes get between
// SIGTERM and SIGKILL.
const stopGrace = 5 * time.Second

// goneWait bounds the wait, after SIGKILL, for the killed processes to
// disappear (be reaped by whoever inherited them).
const goneWait = 2 * time.Second

// runAndWait starts cmd and waits for it. cmd must be started as the leader
// of a new session (Setsid): it then has no controlling terminal, so it can
// neither read from nor write to the terminal dejamo runs in, nor push input
// into it, and the terminal's signals (Ctrl-C) do not reach it. Stopping it
// is therefore up to runAndWait: when ctx ends first, the whole process
// group gets SIGTERM, and whatever is left of it after stopGrace gets
// SIGKILL, also when the leader has already exited.
//
// Its standard input is the null device. Descriptors above 2 that this
// process holds without close-on-exec are marked close-on-exec first, so
// cmd inherits nothing but its standard streams and cmd.ExtraFiles.
func runAndWait(ctx context.Context, cmd *exec.Cmd) (Result, error) {
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		return Result{}, errors.New("sandbox: command not started in a new session")
	}
	if cmd.Stdin != nil {
		return Result{}, errors.New("sandbox: command must read the null device")
	}
	closeInheritedFDs()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		waitErr = stopGroup(cmd.Process.Pid, done)
	}
	res := Result{Duration: time.Since(start), TimedOut: timedOut}
	if waitErr == nil {
		return res, nil
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		res.Exit = ee.ExitCode()
		if res.Exit < 0 {
			res.Exit = 128 // killed by a signal
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				res.Exit = 128 + int(ws.Signal())
			}
		}
		if timedOut {
			res.Exit = 124
		}
		return res, nil
	}
	return res, waitErr
}

// stopGroup ends the process group led by pid, whose Wait result arrives on
// done, and returns that result. It sends SIGTERM, waits until both the
// leader has been waited for and the group is empty, or stopGrace has
// passed, then sends SIGKILL to whatever is left: processes that ignore
// SIGTERM, including ones whose parent has already exited.
func stopGroup(pid int, done <-chan error) error {
	killGroup(pid, syscall.SIGTERM)
	var waitErr error
	exited := false
	grace := time.NewTimer(stopGrace)
	defer grace.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
wait:
	for {
		select {
		case waitErr = <-done:
			exited, done = true, nil
			if !groupAlive(pid) {
				break wait
			}
		case <-tick.C:
			if exited && !groupAlive(pid) {
				break wait
			}
		case <-grace.C:
			break wait
		}
	}
	// While a member is left, the group id cannot be reused, so this
	// reaches only the command's own processes.
	if groupAlive(pid) {
		killGroup(pid, syscall.SIGKILL)
	}
	if !exited {
		waitErr = <-done
	}
	// The killed processes are reaped by whoever inherited them; give that
	// a moment so that the caller does not see them linger.
	deadline := time.Now().Add(goneWait)
	for groupAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return waitErr
}

// groupAlive reports whether the process group pgid still has a member.
func groupAlive(pgid int) bool {
	return syscall.Kill(-pgid, 0) != syscall.ESRCH
}

func killGroup(pid int, sig syscall.Signal) {
	if err := syscall.Kill(-pid, sig); err != nil {
		if p, err := os.FindProcess(pid); err == nil {
			p.Signal(sig)
		}
	}
}

// closeInheritedFDs marks every descriptor above 2 of this process
// close-on-exec. Go opens all its files close-on-exec, and descriptors
// passed through exec.Cmd.ExtraFiles are duplicated into place in the
// child (which clears the flag there), so this only affects descriptors
// dejamo inherited from its own parent with the flag clear: without it, every
// check would inherit them too (for example a descriptor of the caller's
// terminal).
func closeInheritedFDs() {
	d, err := os.Open(fdDir)
	if err != nil {
		return
	}
	names, _ := d.Readdirnames(-1)
	d.Close()
	for _, n := range names {
		fd, err := strconv.Atoi(n)
		if err != nil || fd <= 2 {
			continue
		}
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil && flags&unix.FD_CLOEXEC == 0 {
			unix.CloseOnExec(fd)
		}
	}
}
