//go:build linux

package sandbox

// The task's system call filter.
//
// Where it is installed: the init does not start /bin/sh itself. It starts
// one more copy of this binary (taskArg) in the task's nested user
// namespace, with the task's ids, no capabilities and no_new_privs; that
// stage installs the filter on all of its threads (SECCOMP_FILTER_FLAG_TSYNC)
// and then execs /bin/sh. A filter survives execve and is inherited by every
// child, so the shell and everything it starts run under it, and nothing
// started by the task runs before it. The init itself is never filtered:
// it still needs clone(CLONE_NEWUSER) to create the nested user namespace
// (which the filter denies), and the stage is created by that clone before
// the filter exists.
//
// What it does (see rules and the per-architecture tables):
//   - a call made with a foreign ABI (another audit architecture, or x32 on
//     amd64) kills the process: such a call can only come from a binary
//     built for another ABI, which the filter would otherwise not cover,
//     and returning an error from every call, exit included, would leave
//     such a program running in an undefined state;
//   - calls that only widen the kernel attack surface fail with EPERM;
//   - terminal requests that inject input (ioctl TIOCSTI, TIOCLINUX) fail
//     with EPERM; the task has no controlling terminal and no /dev/tty, so
//     this only matters for a terminal descriptor it should not have;
//   - calls that would let a program obtain a file's content without moving
//     its access time (the read tracker relies on access times) fail with an
//     error that makes ordinary programs fall back to read and write;
//   - calls whose flags live in memory, where a filter cannot see them
//     (clone3, openat2, io_uring), fail with ENOSYS so that the C library
//     and other runtimes fall back to the older call, which is checked;
//   - everything else is allowed.
//
// Every argument the filter inspects is one the kernel truncates to 32 bits
// (int or unsigned int, and the low word of clone's flags), so only the low
// word of each argument is compared.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// taskArg is the argument that turns a re-executed dejamo into the stage that
// installs the filter and execs the task's shell.
const taskArg = "__ns-task"

// Offsets in struct seccomp_data (include/uapi/linux/seccomp.h).
const (
	offNr   = 0
	offArch = 4
	offArgs = 16 // u64 args[6]; the low word comes first on amd64 and arm64
)

// x32SyscallBit marks a system call made through the x32 ABI on amd64
// (__X32_SYSCALL_BIT).
const x32SyscallBit = 0x40000000

// argOp is a test on the low 32 bits of a system call argument.
type argOp int

const (
	opMaskAny argOp = iota // arg & vals[0] != 0
	opIn                   // arg is one of vals
	opNotIn                // arg is none of vals
)

// argTest is one condition on an argument.
type argTest struct {
	arg  int // 0..5
	op   argOp
	vals []uint32
}

// rule makes a system call fail with errno, when all tests hold.
type rule struct {
	name  string
	nr    uint32
	errno unix.Errno
	when  []argTest // empty: always
}

// deny returns an unconditional rule.
func deny(name string, nr int, errno unix.Errno) rule {
	return rule{name: name, nr: uint32(nr), errno: errno}
}

// denyIf returns a rule that applies when all tests hold.
func denyIf(name string, nr int, errno unix.Errno, when ...argTest) rule {
	return rule{name: name, nr: uint32(nr), errno: errno, when: when}
}

func maskAny(arg int, mask uint32) argTest {
	return argTest{arg: arg, op: opMaskAny, vals: []uint32{mask}}
}
func in(arg int, vals ...uint32) argTest    { return argTest{arg: arg, op: opIn, vals: vals} }
func notIn(arg int, vals ...uint32) argTest { return argTest{arg: arg, op: opNotIn, vals: vals} }

// newNamespaceFlags are the clone flags that create namespaces.
const newNamespaceFlags = unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWUSER |
	unix.CLONE_NEWPID | unix.CLONE_NEWNET | unix.CLONE_NEWCGROUP | unix.CLONE_NEWTIME

// allowedPersonalities are the personality(2) arguments Docker's default
// profile allows: PER_LINUX, ADDR_NO_RANDOMIZE, UNAME26, both, and the query.
var allowedPersonalities = []uint32{0x0, 0x0008, 0x20000, 0x20008, 0xffffffff}

// commonRules are the rules for system calls that exist on amd64 and arm64
// alike; archRules (seccomp_linux_<arch>.go) adds the others.
func commonRules() []rule {
	eperm, enosys := unix.EPERM, unix.ENOSYS
	return []rule{
		// Kernel attack surface: file system and namespace administration.
		deny("mount", unix.SYS_MOUNT, eperm),
		deny("umount2", unix.SYS_UMOUNT2, eperm),
		deny("pivot_root", unix.SYS_PIVOT_ROOT, eperm),
		deny("chroot", unix.SYS_CHROOT, eperm),
		deny("move_mount", unix.SYS_MOVE_MOUNT, eperm),
		deny("open_tree", unix.SYS_OPEN_TREE, eperm),
		deny("open_tree_attr", unix.SYS_OPEN_TREE_ATTR, eperm),
		deny("fsopen", unix.SYS_FSOPEN, eperm),
		deny("fsconfig", unix.SYS_FSCONFIG, eperm),
		deny("fsmount", unix.SYS_FSMOUNT, eperm),
		deny("fspick", unix.SYS_FSPICK, eperm),
		deny("mount_setattr", unix.SYS_MOUNT_SETATTR, eperm),
		deny("setns", unix.SYS_SETNS, eperm),
		deny("unshare", unix.SYS_UNSHARE, eperm),
		denyIf("clone", unix.SYS_CLONE, eperm, maskAny(0, newNamespaceFlags)), // flags are argument 0 on amd64 and arm64
		deny("clone3", unix.SYS_CLONE3, enosys),                               // flags in memory; libc falls back to clone
		// Kernel attack surface: the machine as a whole.
		deny("init_module", unix.SYS_INIT_MODULE, eperm),
		deny("finit_module", unix.SYS_FINIT_MODULE, eperm),
		deny("delete_module", unix.SYS_DELETE_MODULE, eperm),
		deny("kexec_load", unix.SYS_KEXEC_LOAD, eperm),
		deny("kexec_file_load", unix.SYS_KEXEC_FILE_LOAD, eperm),
		deny("reboot", unix.SYS_REBOOT, eperm),
		deny("swapon", unix.SYS_SWAPON, eperm),
		deny("swapoff", unix.SYS_SWAPOFF, eperm),
		deny("acct", unix.SYS_ACCT, eperm),
		deny("settimeofday", unix.SYS_SETTIMEOFDAY, eperm),
		deny("clock_settime", unix.SYS_CLOCK_SETTIME, eperm),
		deny("clock_adjtime", unix.SYS_CLOCK_ADJTIME, eperm),
		deny("adjtimex", unix.SYS_ADJTIMEX, eperm),
		deny("sethostname", unix.SYS_SETHOSTNAME, eperm),
		deny("setdomainname", unix.SYS_SETDOMAINNAME, eperm),
		deny("quotactl", unix.SYS_QUOTACTL, eperm),
		deny("quotactl_fd", unix.SYS_QUOTACTL_FD, eperm),
		deny("syslog", unix.SYS_SYSLOG, eperm),
		deny("vhangup", unix.SYS_VHANGUP, eperm),
		deny("nfsservctl", unix.SYS_NFSSERVCTL, eperm),
		deny("lookup_dcookie", unix.SYS_LOOKUP_DCOOKIE, eperm),
		// Kernel attack surface: large subsystems a CI task does not need.
		deny("bpf", unix.SYS_BPF, eperm),
		deny("perf_event_open", unix.SYS_PERF_EVENT_OPEN, eperm),
		deny("userfaultfd", unix.SYS_USERFAULTFD, eperm),
		deny("keyctl", unix.SYS_KEYCTL, eperm),
		deny("add_key", unix.SYS_ADD_KEY, eperm),
		deny("request_key", unix.SYS_REQUEST_KEY, eperm),
		deny("open_by_handle_at", unix.SYS_OPEN_BY_HANDLE_AT, eperm),
		deny("kcmp", unix.SYS_KCMP, eperm),
		deny("process_vm_writev", unix.SYS_PROCESS_VM_WRITEV, eperm),
		deny("process_madvise", unix.SYS_PROCESS_MADVISE, eperm),
		deny("fanotify_init", unix.SYS_FANOTIFY_INIT, eperm),
		denyIf("personality", unix.SYS_PERSONALITY, eperm, notIn(0, allowedPersonalities...)),
		deny("io_uring_setup", unix.SYS_IO_URING_SETUP, enosys),
		deny("io_uring_enter", unix.SYS_IO_URING_ENTER, enosys),
		deny("io_uring_register", unix.SYS_IO_URING_REGISTER, enosys),
		// Read tracking: no content without an access time update.
		denyIf("openat", unix.SYS_OPENAT, eperm, maskAny(2, unix.O_NOATIME)),
		deny("openat2", unix.SYS_OPENAT2, enosys), // flags in memory; callers fall back to openat
		denyIf("fcntl", unix.SYS_FCNTL, eperm, in(1, unix.F_SETFL), maskAny(2, unix.O_NOATIME)),
		denyIf("ioctl", unix.SYS_IOCTL, unix.EOPNOTSUPP, in(1, unix.FICLONE, unix.FICLONERANGE, unix.FIDEDUPERANGE)),
		// Terminals: no input pushed into a terminal (TIOCSTI), and none of
		// the console's operations, which include pasting its selection as
		// input (TIOCLINUX). The request is an unsigned int in the kernel,
		// so the low word is the whole of it; both are below 2^31 and equal
		// on amd64 and arm64. A second rule for ioctl, because the errno
		// differs: the first one's arguments are compared and, when they do
		// not match, this one is tried.
		denyIf("ioctl(tty)", unix.SYS_IOCTL, eperm, in(1, unix.TIOCSTI, unix.TIOCLINUX)),
		deny("copy_file_range", unix.SYS_COPY_FILE_RANGE, enosys),
	}
}

// taskRules is the complete table for this architecture.
func taskRules() []rule { return append(commonRules(), archRules()...) }

// asm assembles a classic BPF program with symbolic jump targets.
type asm struct {
	prog   []unix.SockFilter
	labels map[string]int
	fixups []fixup
}

type fixup struct {
	at     int
	jt, jf string // "" is the next instruction
}

func (a *asm) stmt(code uint16, k uint32) {
	a.prog = append(a.prog, unix.SockFilter{Code: code, K: k})
}

// jump adds a conditional jump; an empty label falls through.
func (a *asm) jump(code uint16, k uint32, jt, jf string) {
	a.fixups = append(a.fixups, fixup{len(a.prog), jt, jf})
	a.stmt(code, k)
}

func (a *asm) label(name string) {
	if a.labels == nil {
		a.labels = map[string]int{}
	}
	a.labels[name] = len(a.prog)
}

func (a *asm) assemble() ([]unix.SockFilter, error) {
	off := func(from int, name string) (uint8, error) {
		if name == "" {
			return 0, nil
		}
		to, ok := a.labels[name]
		if !ok {
			return 0, fmt.Errorf("undefined label %q", name)
		}
		d := to - (from + 1)
		if d < 0 || d > 255 {
			return 0, fmt.Errorf("jump from %d to %q (%d) out of range", from, name, to)
		}
		return uint8(d), nil
	}
	for _, f := range a.fixups {
		var err error
		if a.prog[f.at].Jt, err = off(f.at, f.jt); err != nil {
			return nil, err
		}
		if a.prog[f.at].Jf, err = off(f.at, f.jf); err != nil {
			return nil, err
		}
	}
	if len(a.prog) > unix.BPF_MAXINSNS {
		return nil, fmt.Errorf("filter has %d instructions, more than %d", len(a.prog), unix.BPF_MAXINSNS)
	}
	return a.prog, nil
}

const (
	ldAbs  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	jeqK   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	jsetK  = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
	retK   = unix.BPF_RET | unix.BPF_K
	retKil = unix.SECCOMP_RET_KILL_PROCESS
)

// buildFilter compiles rules for the audit architecture arch. With
// refuseX32, calls numbered with the x32 bit kill the process as well.
func buildFilter(arch uint32, refuseX32 bool, rules []rule) ([]unix.SockFilter, error) {
	var a asm
	a.stmt(ldAbs, offArch)
	a.jump(jeqK, arch, "native", "")
	a.stmt(retK, retKil)
	a.label("native")
	a.stmt(ldAbs, offNr)
	if refuseX32 {
		a.jump(jsetK, x32SyscallBit, "", "rules")
		a.stmt(retK, retKil)
	}
	a.label("rules")
	// The accumulator holds the call number at the start of every rule
	// unless the previous one loaded an argument.
	nrLoaded := true
	for i, r := range rules {
		next := fmt.Sprintf("rule%d", i+1)
		if !nrLoaded {
			a.stmt(ldAbs, offNr)
		}
		a.jump(jeqK, r.nr, "", next)
		for _, t := range r.when {
			if t.arg < 0 || t.arg > 5 || len(t.vals) == 0 {
				return nil, fmt.Errorf("rule %s: bad argument test", r.name)
			}
			a.stmt(ldAbs, uint32(offArgs+8*t.arg))
			switch t.op {
			case opMaskAny:
				a.jump(jsetK, t.vals[0], "", next)
			case opIn:
				match := fmt.Sprintf("rule%d.arg%d", i, t.arg)
				for j, v := range t.vals {
					if j == len(t.vals)-1 {
						a.jump(jeqK, v, "", next)
					} else {
						a.jump(jeqK, v, match, "")
					}
				}
				a.label(match)
			case opNotIn:
				for _, v := range t.vals {
					a.jump(jeqK, v, next, "")
				}
			default:
				return nil, fmt.Errorf("rule %s: unknown test", r.name)
			}
		}
		if r.errno == 0 || r.errno > unix.SECCOMP_RET_DATA {
			return nil, fmt.Errorf("rule %s: bad errno %d", r.name, r.errno)
		}
		a.stmt(retK, unix.SECCOMP_RET_ERRNO|uint32(r.errno))
		a.label(next)
		nrLoaded = len(r.when) == 0
	}
	a.stmt(retK, unix.SECCOMP_RET_ALLOW)
	return a.assemble()
}

// taskFilter is the filter for this architecture.
func taskFilter() ([]unix.SockFilter, error) {
	if nativeAudit == 0 {
		return nil, fmt.Errorf("no system call filter for %s", runtime.GOARCH)
	}
	return buildFilter(nativeAudit, refuseX32, taskRules())
}

// installFilter sets no_new_privs and installs prog on every thread of the
// calling process.
func installFilter(prog []unix.SockFilter) error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("setting no_new_privs: %w", err)
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	r, _, errno := unix.RawSyscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&fprog)))
	runtime.KeepAlive(prog)
	if errno != 0 {
		return fmt.Errorf("installing the system call filter: %w", errno)
	}
	if r != 0 {
		return fmt.Errorf("installing the system call filter: thread %d could not be synchronised", r)
	}
	return nil
}

// taskConfig is what the init hands to the stage.
type taskConfig struct {
	Shell   string
	Env     []string
	Seccomp bool
}

// taskMain is the stage between the init and the task's shell: it runs
// with the task's ids, installs the filter and execs /bin/sh. Its
// environment is empty, so nothing the task controls affects it before the
// filter is in place. Errors go to statusFD, which closes on exec.
func taskMain() int {
	status := os.NewFile(statusFD, "status")
	unix.CloseOnExec(statusFD)
	fail := func(err error) int {
		if status != nil {
			status.WriteString(err.Error())
			status.Close()
		}
		return exitSetup
	}
	f := os.NewFile(configFD, "config")
	if f == nil {
		return fail(errors.New("task stage: no configuration pipe"))
	}
	var cfg taskConfig
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return fail(fmt.Errorf("task stage: reading configuration: %w", err))
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fail(fmt.Errorf("task stage: reading configuration: %w", err))
	}
	// Nothing but the standard streams reaches the shell: the status pipe
	// is close-on-exec already, and so is everything Go opened; anything
	// else inherited is marked here.
	if err := cloexecFrom(3); err != nil {
		return fail(fmt.Errorf("task stage: %w", err))
	}
	if cfg.Seccomp {
		prog, err := taskFilter()
		if err != nil {
			return fail(err)
		}
		if err := installFilter(prog); err != nil {
			return fail(err)
		}
	}
	err = unix.Exec("/bin/sh", []string{"/bin/sh", "-c", cfg.Shell}, cfg.Env)
	return fail(fmt.Errorf("starting the task: exec /bin/sh: %w", err))
}

// cloexecFrom marks every descriptor from first up close-on-exec.
func cloexecFrom(first int) error {
	err := unix.CloseRange(uint(first), ^uint(0), unix.CLOSE_RANGE_CLOEXEC)
	if err == nil {
		return nil
	}
	if err != unix.ENOSYS && err != unix.EINVAL {
		return fmt.Errorf("close_range: %w", err)
	}
	// Before Linux 5.11.
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return fmt.Errorf("listing descriptors: %w", err)
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return fmt.Errorf("listing descriptors: %w", err)
	}
	for _, n := range names {
		if fd, err := strconv.Atoi(n); err == nil && fd >= first {
			unix.CloseOnExec(fd)
		}
	}
	return nil
}
