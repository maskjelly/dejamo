//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// initArg is the argument that turns a re-executed dejamo into a sandbox init.
const initArg = "__ns-init"

// File descriptors the init inherits (cmd.ExtraFiles start at 3).
const (
	configFD = 3 // JSON initConfig, read to EOF
	statusFD = 4 // set-up errors are written here; closed once the task runs
)

// exitSetup is the init's exit status when the sandbox could not be built.
const exitSetup = 125

// selfTestTimeout bounds the self-test of newNamespaceRunner.
const selfTestTimeout = 30 * time.Second

// systemDirs are the host directories every sandbox sees, read-only.
var systemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/etc", "/opt", "/nix"}

// initConfig is what Run hands to the init: the serialisable part of the
// Spec plus what the init cannot find out by itself.
type initConfig struct {
	ViewRoot  string
	RepoRoot  string
	Cwd       string
	Shell     string
	Env       []string
	Home      string
	Tmp       string
	Mounts    []string
	MountRoot string // holds Mounts; never empty here
	ReadOnly  []string
	Network   bool
	Scratch   string // private directory for the new root and overlay layers
	UID, GID  int    // ids of the caller outside the namespaces
	NoSeccomp bool   // DEJAMO_NO_SECCOMP=1 in the caller: no system call filter
}

type nsRunner struct{}

// Name is "ns" only while the system call filter is on. Without the filter
// a task can read a file without moving its access time, so what it reports
// as read is not proof. Such a result gets a name of its own, which a policy
// that asks for "ns" does not accept.
func (nsRunner) Name() string {
	if filterOff() {
		return "ns-nofilter"
	}
	return "ns"
}

func (nsRunner) MirrorsMounts() bool { return false }

// filterOff reports whether the caller switched the system call filter off.
func filterOff() bool { return os.Getenv("DEJAMO_NO_SECCOMP") == "1" }

var (
	selfTestOnce sync.Once
	selfTestErr  error
)

func newNamespaceRunner() (Runner, error) {
	selfTestOnce.Do(func() { selfTestErr = selfTest() })
	if selfTestErr != nil {
		return nil, selfTestErr
	}
	return nsRunner{}, nil
}

// selfTest runs a trivial command through the complete sandbox.
func selfTest() error {
	dir, err := os.MkdirTemp("", "dejamo-ns-selftest-")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNoNamespaces, err)
	}
	defer removeAll(dir)
	view := filepath.Join(dir, "repo")
	tmp := filepath.Join(dir, "tmp")
	for _, d := range []string{view, tmp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return fmt.Errorf("%w: %v", ErrNoNamespaces, err)
		}
	}
	var out, errOut bytes.Buffer
	res, err := nsRunner{}.Run(context.Background(), Spec{
		Name:     "self-test",
		ViewRoot: view,
		RepoRoot: view,
		Shell:    `test "$(id -u)" = "$WANT" && test -r /proc/self/status && echo ok`,
		Env:      []string{"PATH=/usr/bin:/bin", "WANT=" + fmt.Sprint(os.Getuid())},
		Tmp:      tmp,
		Stdout:   &out,
		Stderr:   &errOut,
		Timeout:  selfTestTimeout,
	})
	if err == nil && (res.Exit != 0 || strings.TrimSpace(out.String()) != "ok") {
		err = fmt.Errorf("self-test command exited %d: %s", res.Exit, strings.TrimSpace(errOut.String()))
	}
	if err != nil {
		msg := err.Error()
		if b, rerr := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); rerr == nil && strings.TrimSpace(string(b)) == "1" {
			msg += " (AppArmor restricts unprivileged user namespaces; to allow them run: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0)"
		}
		return fmt.Errorf("%w: %s", ErrNoNamespaces, msg)
	}
	return nil
}

// Run starts the init in fresh namespaces and waits for it.
func (nsRunner) Run(ctx context.Context, s Spec) (Result, error) {
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	scratch, err := os.MkdirTemp(filepath.Dir(s.ViewRoot), ".dejamo-ns-")
	if err != nil {
		return Result{}, fmt.Errorf("sandbox: %w", err)
	}
	defer removeAll(scratch)
	mountRoot := s.MountRoot
	if mountRoot == "" {
		mountRoot = s.RepoRoot
	}
	cfg, err := json.Marshal(initConfig{
		ViewRoot: s.ViewRoot, RepoRoot: s.RepoRoot, Cwd: s.Cwd, Shell: s.Shell,
		Env: s.Env, Home: s.Home, Tmp: s.Tmp, Mounts: s.Mounts, MountRoot: mountRoot, ReadOnly: s.ReadOnly,
		Network: s.Network, Scratch: scratch, UID: os.Getuid(), GID: os.Getgid(),
		NoSeccomp: filterOff(),
	})
	if err != nil {
		return Result{}, err
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer cfgR.Close()
	defer cfgW.Close()
	stR, stW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer stR.Close()

	flags := uintptr(unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID |
		unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWCGROUP)
	if !s.Network {
		flags |= unix.CLONE_NEWNET
	}
	cmd := exec.Command("/proc/self/exe", initArg)
	cmd.Env = []string{} // never the caller's environment: /proc/1/environ is visible inside
	cmd.Stdin = nil      // the null device; the task gets the sandbox's /dev/null
	cmd.Stdout = s.Stdout
	cmd.Stderr = s.Stderr
	cmd.ExtraFiles = []*os.File{cfgR, stW}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 flags,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		// A new session: no controlling terminal (see runAndWait). Its
		// process group is the init alone; the task has its own session
		// inside, and ending the init ends every process of the pid
		// namespace.
		Setsid:    true,
		Pdeathsig: syscall.SIGKILL,
	}

	go func() {
		cfgW.Write(cfg)
		cfgW.Close()
	}()
	status := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stR)
		status <- strings.TrimSpace(string(b))
	}()
	res, err := runAndWait(ctx, cmd)
	// The init holds its own copy; ours must go for the reader to see EOF.
	stW.Close()
	if err != nil {
		stR.Close()
		return res, fmt.Errorf("sandbox: starting init: %w", err)
	}
	if msg := <-status; msg != "" {
		return res, fmt.Errorf("sandbox: %s", msg)
	}
	return res, nil
}

func removeAll(dir string) {
	// Overlay work directories can be left without permissions.
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	os.RemoveAll(dir)
}

// IsInit reports whether this process was started as a sandbox's init (or
// as the stage the init starts the task through).
func IsInit(args []string) bool {
	return len(args) > 1 && (args[1] == initArg || args[1] == taskArg)
}

// InitMain is the entry point of a sandbox's init process: pid 1 of a new
// pid namespace and uid 0 of a new user namespace. It also serves the task
// stage (see seccomp_linux.go).
func InitMain(args []string) int {
	if len(args) > 1 && args[1] == taskArg {
		return taskMain()
	}
	// prctl and the fork of the task must happen on the same thread.
	runtime.LockOSThread()
	status := os.NewFile(statusFD, "status")
	unix.CloseOnExec(statusFD)
	fail := func(err error) int {
		msg := "dejamo sandbox: " + err.Error()
		fmt.Fprintln(os.Stderr, msg)
		if status != nil {
			status.WriteString(err.Error())
			status.Close()
		}
		return exitSetup
	}
	cfg, err := readConfig()
	if err != nil {
		return fail(err)
	}
	if err := buildRoot(cfg); err != nil {
		return fail(err)
	}
	child, err := startTask(cfg)
	if err != nil {
		return fail(err)
	}
	status.Close()
	return supervise(child)
}

func readConfig() (*initConfig, error) {
	f := os.NewFile(configFD, "config")
	if f == nil {
		return nil, errors.New("reading configuration: no configuration pipe")
	}
	defer f.Close()
	var cfg initConfig
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("reading configuration: %w", err)
	}
	if !filepath.IsAbs(cfg.ViewRoot) || !filepath.IsAbs(cfg.RepoRoot) || !filepath.IsAbs(cfg.Scratch) {
		return nil, errors.New("reading configuration: ViewRoot, RepoRoot and scratch must be absolute")
	}
	return &cfg, nil
}

type step struct {
	name string
	fn   func() error
}

// mountStep is a step that mounts something at point (a path inside the
// new root).
type mountStep struct {
	point string
	step
}

// rootMounts lists everything mounted into the new root, ordered so that a
// mount point never lies below one mounted later: binding /tmp after a
// repository below /tmp would hide it. Mount points are sorted by depth,
// which puts every ancestor first; equal depths keep the order below.
func rootMounts(newRoot string, cfg *initConfig) ([]mountStep, error) {
	var ms []mountStep
	add := func(point, name string, fn func() error) {
		ms = append(ms, mountStep{filepath.Clean(point), step{name, fn}})
	}
	for _, d := range systemDirs {
		add(d, "binding system directory "+d, func() error { return bindSystemDir(newRoot, d) })
	}
	for _, p := range cfg.ReadOnly {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("binding read-only paths: read-only path %q is not absolute", p)
		}
		// Bind the resolved path so that the mount point never passes
		// through a symlink of the new root.
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("binding read-only paths: %w", err)
		}
		add(real, "binding read-only path "+real, func() error { return bindReadOnly(newRoot, real, real) })
	}
	add(cfg.RepoRoot, "binding the view", func() error { return bindView(newRoot, cfg.ViewRoot, cfg.RepoRoot) })
	for i, rel := range cfg.Mounts {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("mounting dependency directories: mount %q is not a path inside the repository", rel)
		}
		add(filepath.Join(cfg.RepoRoot, clean), "mounting dependency directories", func() error { return bindMount(newRoot, cfg, i, rel, clean) })
	}
	add("/proc", "mounting /proc", func() error { return mountProc(newRoot) })
	add("/dev", "building /dev", func() error { return buildDev(newRoot) })
	add("/tmp", "binding the temporary directory", func() error { return bindTmp(newRoot, cfg.Tmp) })
	if cfg.Tmp != "" {
		add(cfg.Tmp, "binding the temporary directory", func() error { return bindReadWrite(newRoot, cfg.Tmp, cfg.Tmp) })
	}
	if cfg.Home != "" {
		add(cfg.Home, "binding the home directory", func() error { return bindReadWrite(newRoot, cfg.Home, cfg.Home) })
	}
	if real := resolvConfSource(cfg.Network); real != "" {
		add(real, "binding resolv.conf", func() error { return bindReadOnly(newRoot, real, real) })
	}
	sort.SliceStable(ms, func(i, j int) bool { return pathDepth(ms[i].point) < pathDepth(ms[j].point) })
	return ms, nil
}

// pathDepth is the number of components of the clean absolute path p.
func pathDepth(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

// buildRoot assembles the task's filesystem and network and enters it.
func buildRoot(cfg *initConfig) error {
	newRoot := filepath.Join(cfg.Scratch, "root")
	steps := []step{
		{"making mounts private", makePrivate},
		{"dropping dumpable", func() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }},
		{"creating new root", func() error { return mountRootTmpfs(newRoot) }},
	}
	for _, s := range steps {
		if err := s.fn(); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
	}
	binds, err := rootMounts(newRoot, cfg)
	if err != nil {
		return err
	}
	for _, b := range binds {
		if err := b.fn(); err != nil {
			return fmt.Errorf("%s: %w", b.name, err)
		}
	}
	steps = []step{
		{"entering new root", func() error { return enterRoot(newRoot) }},
		{"setting host name", func() error { return unix.Sethostname([]byte("dejamo")) }},
		{"bringing up loopback", func() error { return loopbackUp(cfg.Network) }},
		{"limiting user namespaces", func() error { return limitUserNamespaces(cfg.UID) }},
		{"masking /proc", maskProc},
	}
	for _, s := range steps {
		if err := s.fn(); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
	}
	return nil
}

func makePrivate() error {
	return unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, "")
}

func mountRootTmpfs(newRoot string) error {
	if err := os.Mkdir(newRoot, 0o755); err != nil {
		return err
	}
	return unix.Mount("tmpfs", newRoot, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755")
}

// bindSystemDir exposes the system directory d (a symlink stays a symlink).
func bindSystemDir(newRoot, d string) error {
	fi, err := os.Lstat(d)
	if err != nil {
		return nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(d)
		if err != nil {
			return err
		}
		return os.Symlink(target, filepath.Join(newRoot, d))
	}
	return bindReadOnly(newRoot, d, d)
}

// bindReadOnly binds the host path src at dst inside newRoot, read-only.
func bindReadOnly(newRoot, src, dst string) error {
	target, err := mountPoint(newRoot, dst, src)
	if err != nil {
		return err
	}
	if err := unix.Mount(src, target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind %s: %w", src, err)
	}
	return makeReadOnly(target, true)
}

// makeReadOnly turns the mount at target read-only. In a user namespace a
// remount must repeat the flags the kernel locked; mount_setattr does not.
func makeReadOnly(target string, recursive bool) error {
	flags := uint(0)
	if recursive {
		flags = unix.AT_RECURSIVE
	}
	err := unix.MountSetattr(unix.AT_FDCWD, target, flags, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV})
	if err == nil {
		return nil
	}
	var st unix.Statfs_t
	if serr := unix.Statfs(target, &st); serr != nil {
		return fmt.Errorf("read-only %s: %v; statfs: %w", target, err, serr)
	}
	keep := uintptr(st.Flags) & (unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
	keep |= unix.MS_NOSUID | unix.MS_NODEV
	if rerr := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|keep, ""); rerr != nil {
		return fmt.Errorf("read-only %s: mount_setattr: %v; remount: %w", target, err, rerr)
	}
	return nil
}

// mountPoint creates the mount point for the absolute path p inside root
// and returns its path. It never follows a symlink: a symlink on the way
// is an error. The mount point is a directory, or an empty file when like
// (a host path) is not a directory.
func mountPoint(root, p, like string) (string, error) {
	isDir := true
	if like != "" {
		fi, err := os.Stat(like)
		if err != nil {
			return "", err
		}
		isDir = fi.IsDir()
	}
	parent, err := mkdirNoFollow(root, filepath.Dir(p))
	if err != nil {
		return "", err
	}
	target := filepath.Join(parent, filepath.Base(p))
	if filepath.Clean(p) == "/" {
		return root, nil
	}
	fi, err := os.Lstat(target)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		return "", fmt.Errorf("%s is a symlink", target)
	case err == nil && fi.IsDir() != isDir:
		return "", fmt.Errorf("%s exists with the wrong type", target)
	case err == nil:
		return target, nil
	case !os.IsNotExist(err):
		return "", err
	}
	if isDir {
		return target, os.Mkdir(target, 0o755)
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return "", err
	}
	return target, f.Close()
}

// mkdirNoFollow creates the directory p (absolute, interpreted inside root)
// one component at a time and refuses symlinks.
func mkdirNoFollow(root, p string) (string, error) {
	cur := root
	for _, part := range strings.Split(filepath.Clean(p), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		if part == ".." {
			return "", fmt.Errorf("path %s has a .. element", p)
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return "", err
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%s is a symlink", cur)
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("%s is not a directory", cur)
		}
	}
	return cur, nil
}

func bindView(newRoot, viewRoot, repoRoot string) error {
	target, err := mountPoint(newRoot, repoRoot, viewRoot)
	if err != nil {
		return err
	}
	// No noatime: the tracker reads access times afterwards.
	if err := unix.Mount(viewRoot, target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	return hardenWritable(target)
}

// hardenWritable adds nosuid and nodev to a writable bind mount. Flags
// passed with MS_BIND itself are ignored by the kernel, and a remount would
// have to repeat the locked ones, so mount_setattr does it.
func hardenWritable(target string) error {
	attr := &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV}
	if err := unix.MountSetattr(unix.AT_FDCWD, target, 0, attr); err != nil {
		var st unix.Statfs_t
		if serr := unix.Statfs(target, &st); serr != nil {
			return fmt.Errorf("nosuid,nodev %s: %v; statfs: %w", target, err, serr)
		}
		keep := uintptr(st.Flags) & (unix.MS_NOEXEC | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
		if rerr := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_NOSUID|unix.MS_NODEV|keep, ""); rerr != nil {
			return fmt.Errorf("nosuid,nodev %s: mount_setattr: %v; remount: %w", target, err, rerr)
		}
	}
	return nil
}

// bindMount exposes the dependency directory clean (cfg.Mounts[i], checked
// to be inside the repository) found below MountRoot at its place in the
// view, as a private overlay when possible.
func bindMount(newRoot string, cfg *initConfig, i int, rel, clean string) error {
	src, err := realSource(cfg.MountRoot, clean)
	if err != nil {
		return fmt.Errorf("mount %s: %w", rel, err)
	}
	if src == "" {
		return nil // nothing installed there
	}
	// The mount point is inside the view, whose content the task's
	// author controls: refuse symlinks anywhere on the way.
	viewInRoot := filepath.Join(newRoot, cfg.RepoRoot)
	target, err := mkdirNoFollow(viewInRoot, string(filepath.Separator)+clean)
	if err != nil {
		return fmt.Errorf("mount %s: %w", rel, err)
	}
	if err := overlayMount(src, target, filepath.Join(cfg.Scratch, fmt.Sprintf("ovl-%d", i))); err == nil {
		return nil
	}
	if err := unix.Mount(src, target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("mount %s: bind: %w", rel, err)
	}
	if err := makeReadOnly(target, true); err != nil {
		return fmt.Errorf("mount %s: %w", rel, err)
	}
	return nil
}

// realSource returns the directory rel below mountRoot (the real
// repository or where setup installed dependencies), or "" when it does
// not exist. Symlinks on the way from mountRoot are refused.
func realSource(mountRoot, rel string) (string, error) {
	cur := mountRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%s is a symlink in the mount root", cur)
		}
		if !fi.IsDir() {
			return "", nil
		}
	}
	return cur, nil
}

// overlayOptionUnsafe are characters overlayfs would parse inside a path.
const overlayOptionUnsafe = ",:\\"

func overlayMount(lower, target, layers string) error {
	if strings.ContainsAny(lower, overlayOptionUnsafe) || strings.ContainsAny(layers, overlayOptionUnsafe) {
		return errors.New("path cannot be passed to overlayfs")
	}
	upper := filepath.Join(layers, "upper")
	work := filepath.Join(layers, "work")
	for _, d := range []string{layers, upper, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr", lower, upper, work)
	return unix.Mount("overlay", target, "overlay", unix.MS_NOSUID|unix.MS_NODEV, opts)
}

func mountProc(newRoot string) error {
	target, err := mountPoint(newRoot, "/proc", "")
	if err != nil {
		return err
	}
	// Never fall back to the host's /proc: it would show host processes.
	return unix.Mount("proc", target, "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "")
}

// devNodes are the host devices bound into the sandbox's /dev. There is no
// tty: /dev/tty would let the task reach the caller's terminal (writing to
// it, or pushing input into it with TIOCSTI) if it ever had one as its
// controlling terminal. Programs that open /dev/tty get ENOENT.
var devNodes = []string{"null", "zero", "full", "random", "urandom"}

func buildDev(newRoot string) error {
	dev, err := mountPoint(newRoot, "/dev", "")
	if err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", dev, "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "mode=0755"); err != nil {
		return err
	}
	for _, name := range devNodes {
		src := "/dev/" + name
		if _, err := os.Stat(src); err != nil {
			continue
		}
		target, err := mountPoint(newRoot, src, src)
		if err != nil {
			return err
		}
		if err := unix.Mount(src, target, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind %s: %w", src, err)
		}
	}
	links := [][2]string{{"/proc/self/fd", "fd"}, {"/proc/self/fd/0", "stdin"}, {"/proc/self/fd/1", "stdout"}, {"/proc/self/fd/2", "stderr"}}
	for _, l := range links {
		if err := os.Symlink(l[0], filepath.Join(dev, l[1])); err != nil {
			return err
		}
	}
	shm, err := mountPoint(newRoot, "/dev/shm", "")
	if err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", shm, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777"); err != nil {
		return err
	}
	return makeReadOnly(dev, false)
}

// bindTmp presents tmp (or an empty tmpfs) as /tmp. tmp is also bound at
// its own path, by rootMounts.
func bindTmp(newRoot, tmp string) error {
	if tmp != "" {
		return bindReadWrite(newRoot, tmp, "/tmp")
	}
	target, err := mountPoint(newRoot, "/tmp", "")
	if err != nil {
		return err
	}
	return unix.Mount("tmpfs", target, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777")
}

func bindReadWrite(newRoot, src, dst string) error {
	target, err := mountPoint(newRoot, dst, src)
	if err != nil {
		return err
	}
	if err := unix.Mount(src, target, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s: %w", src, err)
	}
	return hardenWritable(target)
}

// resolvConfSource returns the file to bind so that DNS works when the
// host's /etc/resolv.conf points into a directory the sandbox does not see
// (often /run), or "".
func resolvConfSource(network bool) string {
	if !network {
		return ""
	}
	real, err := filepath.EvalSymlinks("/etc/resolv.conf")
	if err != nil || real == "/etc/resolv.conf" {
		return ""
	}
	for _, d := range systemDirs {
		if real == d || strings.HasPrefix(real, d+"/") {
			return "" // already visible
		}
	}
	return real
}

func enterRoot(newRoot string) error {
	// The new root itself becomes read-only once everything is mounted.
	if err := makeReadOnly(newRoot, false); err != nil {
		return err
	}
	if err := unix.Chdir(newRoot); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detaching old root: %w", err)
	}
	return unix.Chdir("/")
}

func loopbackUp(network bool) error {
	if network {
		return nil // the host's network namespace: leave it alone
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP | unix.IFF_RUNNING)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// limitUserNamespaces caps the user namespaces that may be created below
// the init's: one for the task when it runs in a nested namespace, none
// otherwise. A task can then not create namespaces of its own (and so not
// mount anything, even in a namespace it owns).
func limitUserNamespaces(uid int) error {
	limit := "1"
	if uid == 0 {
		limit = "0"
	}
	return os.WriteFile("/proc/sys/user/max_user_namespaces", []byte(limit), 0)
}

// Parts of /proc that act on the whole machine. They are protected by
// ownership only, which is not enough when the caller is root: its task is
// uid 0 on the host, without capabilities but passing every permission
// check on root-owned files. The same list container runtimes use.
var (
	procReadOnly = []string{"/proc/sys", "/proc/sysrq-trigger", "/proc/irq", "/proc/bus", "/proc/fs"}
	procMasked   = []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/proc/sched_debug", "/proc/latency_stats", "/proc/kmsg"}
	procHidden   = []string{"/proc/acpi", "/proc/scsi", "/proc/asound"}
)

// maskProc runs inside the new root, after the init's last write to
// /proc/sys.
func maskProc() error {
	for _, p := range procReadOnly {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if err := unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("bind %s: %w", p, err)
		}
		if err := makeReadOnly(p, true); err != nil {
			return err
		}
	}
	for _, p := range procMasked {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if err := unix.Mount("/dev/null", p, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("mask %s: %w", p, err)
		}
	}
	for _, p := range procHidden {
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
			continue
		}
		if err := unix.Mount("tmpfs", p, "tmpfs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=0"); err != nil {
			return fmt.Errorf("hide %s: %w", p, err)
		}
	}
	return nil
}

// startTask starts the task's shell with the caller's ids and no
// capabilities. It must run on the locked thread.
//
// The init starts the task stage (taskMain, a copy of this binary) rather
// than /bin/sh: the stage installs the system call filter on itself and
// execs the shell, so the filter covers the task and all its descendants
// while the init stays unfiltered. The init has to: creating the task's
// user namespace below needs clone(CLONE_NEWUSER), which the filter denies.
// The stage reports a failure before the exec through a close-on-exec
// pipe; EOF without a message means the shell is running.
func startTask(cfg *initConfig) (*os.Process, error) {
	dir := filepath.Join(cfg.RepoRoot, filepath.FromSlash(cfg.Cwd))
	tcfg, err := json.Marshal(taskConfig{
		Shell:   cfg.Shell,
		Env:     append(append([]string{}, cfg.Env...), "PWD="+dir),
		Seccomp: !cfg.NoSeccomp,
	})
	if err != nil {
		return nil, err
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer cfgR.Close()
	defer cfgW.Close()
	stR, stW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stR.Close()
	defer stW.Close()
	cmd := exec.Command("/proc/self/exe", taskArg)
	cmd.Dir = dir
	cmd.Env = []string{} // the stage runs before the filter: nothing of the task's reaches it
	cmd.Stdin = nil      // the sandbox's /dev/null
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{cfgR, stW}
	// Its own session, so that it is a session leader without a controlling
	// terminal whatever the init has; supervise signals its process group.
	attr := &syscall.SysProcAttr{Setsid: true}
	if cfg.UID != 0 {
		attr.Cloneflags = unix.CLONE_NEWUSER
		attr.UidMappings = []syscall.SysProcIDMap{{ContainerID: cfg.UID, HostID: 0, Size: 1}}
		attr.GidMappings = []syscall.SysProcIDMap{{ContainerID: cfg.GID, HostID: 0, Size: 1}}
		attr.GidMappingsEnableSetgroups = false
	} else if err := dropRootPowers(); err != nil {
		return nil, fmt.Errorf("dropping root privileges: %w", err)
	}
	cmd.SysProcAttr = attr
	if err := newSessionKeyring(); err != nil {
		return nil, fmt.Errorf("detaching the session keyring: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("setting no_new_privs: %w", err)
	}
	// Go reports a failed chdir as a failed exec of the program.
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("starting the task: working directory: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the task: %w", err)
	}
	cfgR.Close()
	stW.Close()
	_, werr := cfgW.Write(tcfg)
	cfgW.Close()
	msg, _ := io.ReadAll(stR)
	if len(msg) == 0 && werr != nil {
		msg = []byte("starting the task: passing the configuration: " + werr.Error())
	}
	if len(msg) != 0 {
		var ws unix.WaitStatus
		unix.Kill(cmd.Process.Pid, unix.SIGKILL)
		unix.Wait4(cmd.Process.Pid, &ws, 0, nil)
		return nil, errors.New(strings.TrimSpace(string(msg)))
	}
	return cmd.Process, nil
}

// newSessionKeyring gives the locked thread, and so the task forked from
// it, a new anonymous session keyring. The one inherited from the caller
// may hold its credentials.
func newSessionKeyring() error {
	if _, _, errno := unix.Syscall(unix.SYS_KEYCTL, unix.KEYCTL_JOIN_SESSION_KEYRING, 0, 0); errno != 0 && errno != unix.ENOSYS {
		return errno
	}
	return nil
}

// dropRootPowers is for a caller that is root: the task stays uid 0 but
// execve must not give it capabilities. It acts on the locked thread, which
// the task is forked from.
func dropRootPowers() error {
	for c := 0; c <= unix.CAP_LAST_CAP; c++ {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(c), 0, 0, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("dropping capability %d from the bounding set: %w", c, err)
		}
	}
	const bits = 1<<0 | 1<<1 | 1<<2 | 1<<3 // SECBIT_NOROOT(_LOCKED), SECBIT_NO_SETUID_FIXUP(_LOCKED)
	return unix.Prctl(unix.PR_SET_SECUREBITS, bits, 0, 0, 0)
}

// supervise forwards termination signals to the task, reaps every process
// that ends up as a child of pid 1, and returns the task's exit status.
func supervise(child *os.Process) int {
	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, unix.SIGTERM, unix.SIGINT, unix.SIGHUP, unix.SIGCHLD)
	for {
		if code, done := reap(child.Pid); done {
			return code
		}
		sig := <-sigs
		if sig != unix.SIGCHLD {
			unix.Kill(-child.Pid, sig.(syscall.Signal))
		}
	}
}

// reap collects every finished process and reports the task's status once
// it has ended.
func reap(task int) (int, bool) {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return 0, false
		}
		if pid != task {
			continue
		}
		if ws.Signaled() {
			return 128 + int(ws.Signal()), true
		}
		return ws.ExitStatus(), true
	}
}
