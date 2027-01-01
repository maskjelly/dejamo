package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Removing a run's directories costs about as much as creating them, and on
// a large repository it goes on for minutes after the run has ended. A run
// that starts meanwhile competes with it for the file system: it freezes
// slower and its tasks run slower. So removal is left to a process of its
// own that works only while no run with work to do is active.
//
// Such a run holds a shared lock on one file under the dejamo home. The
// removing process looks at that lock between small batches and waits while
// it is held. This is about speed only. Nothing a run reads or records
// depends on it: every run works in directories of its own.

// remover is the command that removes a directory in the background, given
// the lock file and the directory as arguments. Without one, rm does it and
// does not wait for anybody.
var remover atomic.Pointer[[]string]

// busyPath is the file a run with work to do holds a shared lock on.
func busyPath() string {
	return filepath.Join(Home(), "runs", "busy")
}

// busy marks this process as a run with work to do, until the function it
// returns is called. Failing to do so costs speed and nothing else.
func busy() (release func()) {
	path := busyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return func() {}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return func() {}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		f.Close()
		return func() {}
	}
	return func() { f.Close() }
}

// discard removes a directory tree without making the caller wait for it.
// The tree is renamed out of the way and a detached process does the work.
// Whatever that leaves behind, a later run's sweep removes.
func discard(dir string) {
	gone := dir + ".gone"
	if err := os.Rename(dir, gone); err != nil {
		os.RemoveAll(dir)
		return
	}
	removeLater(gone)
}

// removeLater removes a tree nobody uses any more, in a process of its own.
func removeLater(gone string) {
	args := []string{"/bin/rm", "-rf", gone}
	if r := remover.Load(); r != nil && len(*r) > 0 {
		args = append(append([]string(nil), *r...), busyPath(), gone)
	}
	if runtime.GOOS == "darwin" {
		// Background priority keeps the removal out of the way of whatever
		// else the machine is doing.
		if _, err := os.Stat("/usr/sbin/taskpolicy"); err == nil {
			args = append([]string{"/usr/sbin/taskpolicy", "-b"}, args...)
		}
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(gone)
		return
	}
	cmd.Process.Release()
}

// removeBatch is how many entries RemoveWhenIdle removes between two looks
// at the lock: few enough that a run which starts waits for milliseconds.
const removeBatch = 64

// RemoveWhenIdle removes the directory tree dir, and stops for as long as a
// run holds the lock file. It removes only what removeLater hands over: a
// directory whose name ends in ".gone". Symbolic links are removed, never
// followed.
func RemoveWhenIdle(lockPath, dir string) error {
	if !strings.HasSuffix(filepath.Base(filepath.Clean(dir)), ".gone") {
		return &os.PathError{Op: "remove", Path: dir, Err: os.ErrInvalid}
	}
	// The lock file is only ever opened here, never created: a directory
	// this process is asked to remove may be all that is left of a dejamo
	// home somebody is removing. Without the file no run holds it. One may
	// create it later, so each look tries again.
	var lock *os.File
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	idle := func() {
		for {
			if lock == nil {
				f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
				if err != nil {
					return
				}
				lock = f
			}
			if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	removed := 0
	var walk func(d string)
	walk = func(d string) {
		entries, err := os.ReadDir(d)
		if err != nil {
			// A task may have taken its own access to the directory away.
			os.Chmod(d, 0o700)
			entries, _ = os.ReadDir(d)
		}
		for _, en := range entries {
			p := filepath.Join(d, en.Name())
			if en.IsDir() {
				walk(p)
			} else if err := os.Remove(p); err != nil {
				os.Chmod(d, 0o700)
				os.Remove(p)
			}
			if removed++; removed%removeBatch == 0 {
				idle()
			}
		}
		os.Remove(d)
	}
	idle()
	walk(dir)
	return os.RemoveAll(dir) // whatever the walk could not remove
}
