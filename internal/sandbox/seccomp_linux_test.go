//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	testHelpers["syscalls"] = helperSyscalls
	testHelpers["traceme"] = helperTraceme
	testHelpers["goio"] = helperGoIO
	testHelpers["noatime-read"] = helperNoatimeRead
}

// ---------------------------------------------------------------------------
// The program itself, without a kernel: shape and decisions.

// bpfRun interprets the instructions buildFilter emits on one seccomp_data.
func bpfRun(t *testing.T, prog []unix.SockFilter, nr, arch uint32, args [6]uint64) uint32 {
	t.Helper()
	var data [64]byte
	put := func(off int, v uint32) {
		data[off], data[off+1], data[off+2], data[off+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	}
	put(offNr, nr)
	put(offArch, arch)
	for i, a := range args {
		put(offArgs+8*i, uint32(a))
		put(offArgs+8*i+4, uint32(a>>32))
	}
	var acc uint32
	for pc := 0; pc < len(prog); pc++ {
		in := prog[pc]
		switch in.Code {
		case ldAbs:
			if in.K%4 != 0 || in.K+4 > uint32(len(data)) {
				t.Fatalf("pc %d: load at %d", pc, in.K)
			}
			acc = uint32(data[in.K]) | uint32(data[in.K+1])<<8 | uint32(data[in.K+2])<<16 | uint32(data[in.K+3])<<24
		case jeqK:
			if acc == in.K {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		case jsetK:
			if acc&in.K != 0 {
				pc += int(in.Jt)
			} else {
				pc += int(in.Jf)
			}
		case retK:
			return in.K
		default:
			t.Fatalf("pc %d: unexpected opcode %#x", pc, in.Code)
		}
	}
	t.Fatal("ran off the end of the program")
	return 0
}

func mustFilter(t *testing.T) []unix.SockFilter {
	t.Helper()
	prog, err := taskFilter()
	if err != nil {
		t.Fatal(err)
	}
	return prog
}

// Every jump lands inside the program, every path ends in a return, and
// the last instruction allows.
func TestSeccompProgramShape(t *testing.T) {
	prog := mustFilter(t)
	t.Logf("%s: %d rules, %d instructions", runtime.GOARCH, len(taskRules()), len(prog))
	if len(prog) == 0 || len(prog) > unix.BPF_MAXINSNS {
		t.Fatalf("length %d", len(prog))
	}
	last := prog[len(prog)-1]
	if last.Code != retK || last.K != unix.SECCOMP_RET_ALLOW {
		t.Fatalf("last instruction %+v, want ret ALLOW", last)
	}
	for pc, in := range prog {
		switch in.Code {
		case retK:
		case ldAbs:
			if pc+1 >= len(prog) {
				t.Fatalf("pc %d: falls off the end", pc)
			}
		case jeqK, jsetK:
			if pc+1+int(in.Jt) >= len(prog) || pc+1+int(in.Jf) >= len(prog) {
				t.Fatalf("pc %d: jump out of the program: %+v", pc, in)
			}
		default:
			t.Fatalf("pc %d: unexpected opcode %#x", pc, in.Code)
		}
	}
	// A number may have several rules only when all of them are
	// conditional: an unconditional one would hide the others.
	seen := map[uint32]rule{}
	for _, r := range taskRules() {
		if prev, ok := seen[r.nr]; ok && (len(prev.when) == 0 || len(r.when) == 0) {
			t.Errorf("%s and %s share number %d", prev.name, r.name, r.nr)
		}
		seen[r.nr] = r
	}
	// A label that is never defined, or a jump that is too long, is an error.
	var a asm
	a.jump(jeqK, 1, "nowhere", "")
	if _, err := a.assemble(); err == nil {
		t.Error("undefined label accepted")
	}
	a = asm{}
	a.jump(jeqK, 1, "far", "")
	for i := 0; i < 300; i++ {
		a.stmt(retK, 0)
	}
	a.label("far")
	a.stmt(retK, 0)
	if _, err := a.assemble(); err == nil {
		t.Error("jump of 300 accepted")
	}
}

func ruleNr(t *testing.T, name string) (uint32, bool) {
	for _, r := range taskRules() {
		if r.name == name {
			return r.nr, true
		}
	}
	return 0, false
}

// Decisions of the program on synthetic calls. This runs on whatever
// architecture the test binary was built for, so building it for amd64 and
// running it under emulation exercises the amd64 table.
func TestSeccompDecisions(t *testing.T) {
	prog := mustFilter(t)
	errno := func(e unix.Errno) uint32 { return unix.SECCOMP_RET_ERRNO | uint32(e) }
	const allow = unix.SECCOMP_RET_ALLOW
	const kill = unix.SECCOMP_RET_KILL_PROCESS
	type call struct {
		name string
		nr   uint32
		args [6]uint64
		want uint32
	}
	nr := func(name string) uint32 {
		n, ok := ruleNr(t, name)
		if !ok {
			t.Fatalf("no rule %s", name)
		}
		return n
	}
	var calls []call
	// Every unconditional rule.
	for _, r := range taskRules() {
		if len(r.when) == 0 {
			calls = append(calls, call{r.name, r.nr, [6]uint64{}, errno(r.errno)})
		}
	}
	ns := []uint64{unix.CLONE_NEWNS, unix.CLONE_NEWUTS, unix.CLONE_NEWIPC, unix.CLONE_NEWUSER,
		unix.CLONE_NEWPID, unix.CLONE_NEWNET, unix.CLONE_NEWCGROUP, unix.CLONE_NEWTIME}
	for _, f := range ns {
		calls = append(calls, call{fmt.Sprintf("clone %#x", f), nr("clone"), [6]uint64{f | uint64(unix.SIGCHLD)}, errno(unix.EPERM)})
	}
	thread := uint64(unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_THREAD |
		unix.CLONE_SYSVSEM | unix.CLONE_SETTLS | unix.CLONE_PARENT_SETTID | unix.CLONE_CHILD_CLEARTID)
	calls = append(calls,
		call{"clone thread", nr("clone"), [6]uint64{thread}, allow},
		call{"clone fork", nr("clone"), [6]uint64{uint64(unix.SIGCHLD)}, allow},
		call{"clone vfork pidfd", nr("clone"), [6]uint64{unix.CLONE_VM | unix.CLONE_VFORK | unix.CLONE_PIDFD | uint64(unix.SIGCHLD)}, allow},
		call{"clone newuser in another argument", nr("clone"), [6]uint64{uint64(unix.SIGCHLD), unix.CLONE_NEWUSER, unix.CLONE_NEWUSER, unix.CLONE_NEWUSER}, allow},
		call{"openat plain", nr("openat"), [6]uint64{uint64(0xffffff9c), 0x1000, unix.O_RDONLY | unix.O_CLOEXEC}, allow},
		call{"openat noatime", nr("openat"), [6]uint64{uint64(0xffffff9c), 0x1000, unix.O_RDONLY | unix.O_NOATIME}, errno(unix.EPERM)},
		call{"openat noatime in mode", nr("openat"), [6]uint64{uint64(0xffffff9c), 0x1000, unix.O_RDONLY, unix.O_NOATIME}, allow},
		call{"fcntl setfl noatime", nr("fcntl"), [6]uint64{3, unix.F_SETFL, unix.O_NOATIME | unix.O_NONBLOCK}, errno(unix.EPERM)},
		call{"fcntl setfl nonblock", nr("fcntl"), [6]uint64{3, unix.F_SETFL, unix.O_NONBLOCK}, allow},
		call{"fcntl getfl", nr("fcntl"), [6]uint64{3, unix.F_GETFL, unix.O_NOATIME}, allow},
		call{"fcntl setfd", nr("fcntl"), [6]uint64{3, unix.F_SETFD, unix.O_NOATIME}, allow},
		call{"ioctl ficlone", nr("ioctl"), [6]uint64{3, unix.FICLONE, 4}, errno(unix.EOPNOTSUPP)},
		call{"ioctl ficlonerange", nr("ioctl"), [6]uint64{3, unix.FICLONERANGE, 4}, errno(unix.EOPNOTSUPP)},
		call{"ioctl fideduperange", nr("ioctl"), [6]uint64{3, unix.FIDEDUPERANGE, 4}, errno(unix.EOPNOTSUPP)},
		call{"ioctl tcgets", nr("ioctl"), [6]uint64{0, unix.TCGETS, 4}, allow},
		call{"ioctl ficlone in high word", nr("ioctl"), [6]uint64{3, unix.TCGETS | uint64(unix.FICLONE)<<32, 4}, allow},
		call{"ioctl tiocsti", nr("ioctl"), [6]uint64{0, unix.TIOCSTI, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tiocsti fd 2", nr("ioctl"), [6]uint64{2, unix.TIOCSTI, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tiocsti fd -1", nr("ioctl"), [6]uint64{^uint64(0), unix.TIOCSTI, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tiocsti high word set", nr("ioctl"), [6]uint64{0, 0xffffffff00000000 | unix.TIOCSTI, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tioclinux", nr("ioctl"), [6]uint64{0, unix.TIOCLINUX, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tioclinux high word set", nr("ioctl"), [6]uint64{0, 1<<32 | unix.TIOCLINUX, 0x1000}, errno(unix.EPERM)},
		call{"ioctl tiocsti in high word", nr("ioctl"), [6]uint64{0, unix.TCGETS | uint64(unix.TIOCSTI)<<32, 4}, allow},
		call{"ioctl tiocsti as argument", nr("ioctl"), [6]uint64{unix.TIOCSTI, unix.TCGETS, unix.TIOCSTI}, allow},
		call{"ioctl tiocgwinsz", nr("ioctl"), [6]uint64{1, unix.TIOCGWINSZ, 0x1000}, allow},
		call{"ioctl tiocinq", nr("ioctl"), [6]uint64{3, unix.TIOCINQ, 0x1000}, allow},
		call{"personality 0x400000", nr("personality"), [6]uint64{0x400000}, errno(unix.EPERM)},
		call{"personality 0x10000", nr("personality"), [6]uint64{0x10000}, errno(unix.EPERM)},
		call{"read", unix.SYS_READ, [6]uint64{}, allow},
		call{"write", unix.SYS_WRITE, [6]uint64{}, allow},
		call{"execve", unix.SYS_EXECVE, [6]uint64{}, allow},
		call{"wait4", unix.SYS_WAIT4, [6]uint64{}, allow},
		call{"kill", unix.SYS_KILL, [6]uint64{}, allow},
		call{"exit_group", unix.SYS_EXIT_GROUP, [6]uint64{}, allow},
		call{"ptrace", unix.SYS_PTRACE, [6]uint64{unix.PTRACE_TRACEME}, allow},
		call{"seccomp", unix.SYS_SECCOMP, [6]uint64{}, allow},
		call{"prctl", unix.SYS_PRCTL, [6]uint64{}, allow},
		call{"sendfile", unix.SYS_SENDFILE, [6]uint64{}, allow},
		call{"mmap", unix.SYS_MMAP, [6]uint64{}, allow},
		call{"process_vm_readv", unix.SYS_PROCESS_VM_READV, [6]uint64{}, allow},
	)
	for _, p := range allowedPersonalities {
		calls = append(calls, call{fmt.Sprintf("personality %#x", p), nr("personality"), [6]uint64{uint64(p)}, allow})
	}
	if n, ok := ruleNr(t, "open"); ok {
		calls = append(calls,
			call{"open plain", n, [6]uint64{0x1000, unix.O_RDONLY}, allow},
			call{"open noatime", n, [6]uint64{0x1000, unix.O_RDONLY | unix.O_NOATIME}, errno(unix.EPERM)},
			call{"open noatime as mode", n, [6]uint64{0x1000, unix.O_RDONLY, unix.O_NOATIME}, allow},
		)
	} else if runtime.GOARCH == "amd64" {
		t.Fatal("no open rule on amd64")
	}
	for _, c := range calls {
		if got := bpfRun(t, prog, c.nr, nativeAudit, c.args); got != c.want {
			t.Errorf("%s (nr %d, args %#x): %#x, want %#x", c.name, c.nr, c.args[:3], got, c.want)
		}
	}
	// Any foreign ABI is killed, whatever the call.
	for _, arch := range []uint32{unix.AUDIT_ARCH_I386, unix.AUDIT_ARCH_ARM, unix.AUDIT_ARCH_X86_64, unix.AUDIT_ARCH_AARCH64, 0} {
		if arch == nativeAudit {
			continue
		}
		for _, n := range []uint32{0, unix.SYS_READ, unix.SYS_EXIT_GROUP} {
			if got := bpfRun(t, prog, n, arch, [6]uint64{}); got != kill {
				t.Errorf("arch %#x nr %d: %#x, want kill", arch, n, got)
			}
		}
	}
	if refuseX32 {
		for _, n := range []uint32{0, 1, 2, 60, 231, 512, 547} { // read write open exit exit_group, x32-only 512+
			if got := bpfRun(t, prog, x32SyscallBit|n, nativeAudit, [6]uint64{}); got != kill {
				t.Errorf("x32 nr %d: %#x, want kill", n, got)
			}
		}
	}
	t.Logf("%s: %d synthetic calls checked", runtime.GOARCH, len(calls))
}

// ---------------------------------------------------------------------------
// Helpers run inside the sandbox.

func errName(err error) string {
	if err == nil {
		return "OK"
	}
	var e unix.Errno
	if errors.As(err, &e) {
		if n := unix.ErrnoName(e); n != "" {
			return n
		}
		return fmt.Sprintf("errno%d", int(e))
	}
	return "error:" + err.Error()
}

func errnoName(e unix.Errno) string {
	if e == 0 {
		return "OK"
	}
	return errName(e)
}

// helperSyscalls makes raw calls and prints "name RESULT" for each. args[0]
// is a file the task owns.
func helperSyscalls(args []string) int {
	file := args[0]
	pb, _ := unix.BytePtrFromString(file)
	p := uintptr(unsafe.Pointer(pb))
	res := map[string]string{}
	set := func(name string, e unix.Errno) { res[name] = errnoName(e) }
	sys := func(nr uintptr, a ...uintptr) unix.Errno {
		var v [6]uintptr
		copy(v[:], a)
		r, _, e := unix.Syscall6(nr, v[0], v[1], v[2], v[3], v[4], v[5])
		if e == 0 && nr == unix.SYS_OPENAT || e == 0 && nr == unix.SYS_OPENAT2 || e == 0 && nr == unix.SYS_USERFAULTFD {
			unix.Close(int(r))
		}
		return e
	}
	res["mount"] = errName(unix.Mount("none", "/tmp", "tmpfs", 0, ""))
	res["unshare(NEWNS)"] = errName(unix.Unshare(unix.CLONE_NEWNS))
	res["unshare(NEWUSER)"] = errName(unix.Unshare(unix.CLONE_NEWUSER))
	for _, c := range []struct {
		name  string
		flags uintptr
	}{{"clone(NEWUSER)", unix.CLONE_NEWUSER}, {"clone(NEWNET)", unix.CLONE_NEWNET}, {"clone(plain)", 0}} {
		cmd := exec.Command("/bin/true")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: c.flags}
		res[c.name] = errName(cmd.Run())
	}
	set("clone3", sys(unix.SYS_CLONE3, 0, 0)) // size 0: EINVAL from the kernel itself
	set("setns", sys(unix.SYS_SETNS, ^uintptr(0), 0))
	set("bpf", sys(unix.SYS_BPF, unix.BPF_PROG_LOAD, 0, 0))
	set("perf_event_open", sys(unix.SYS_PERF_EVENT_OPEN, 0, 0, ^uintptr(0), ^uintptr(0), 0))
	set("userfaultfd", sys(unix.SYS_USERFAULTFD, 1 /* UFFD_USER_MODE_ONLY */))
	set("keyctl", sys(unix.SYS_KEYCTL, unix.KEYCTL_GET_KEYRING_ID, uintptr(0xfffffffd) /* KEY_SPEC_SESSION_KEYRING */, 0))
	set("io_uring_setup", sys(unix.SYS_IO_URING_SETUP, 1, 0))
	atFDCWD := uintptr(0xffffff9c)
	set("openat(NOATIME)", sys(unix.SYS_OPENAT, atFDCWD, p, unix.O_RDONLY|unix.O_NOATIME|unix.O_CLOEXEC))
	set("openat(plain)", sys(unix.SYS_OPENAT, atFDCWD, p, unix.O_RDONLY|unix.O_CLOEXEC))
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC}
	set("openat2", sys(unix.SYS_OPENAT2, atFDCWD, p, uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how)))
	if fd, err := unix.Open(file, unix.O_RDONLY|unix.O_CLOEXEC, 0); err == nil {
		set("fcntl(SETFL,NOATIME)", sys(unix.SYS_FCNTL, uintptr(fd), unix.F_SETFL, unix.O_NOATIME))
		set("fcntl(SETFL,NONBLOCK)", sys(unix.SYS_FCNTL, uintptr(fd), unix.F_SETFL, unix.O_NONBLOCK))
		unix.Close(fd)
	} else {
		res["fcntl(SETFL,NOATIME)"] = "open: " + errName(err)
	}
	set("ioctl(FICLONE)", sys(unix.SYS_IOCTL, ^uintptr(0), unix.FICLONE, ^uintptr(0)))
	c := byte('x')
	set("ioctl(TIOCSTI)", sys(unix.SYS_IOCTL, 0, unix.TIOCSTI, uintptr(unsafe.Pointer(&c))))
	set("ioctl(TIOCLINUX)", sys(unix.SYS_IOCTL, 0, unix.TIOCLINUX, uintptr(unsafe.Pointer(&c))))
	set("copy_file_range", sys(unix.SYS_COPY_FILE_RANGE, ^uintptr(0), 0, ^uintptr(0), 0, 1, 0))
	set("personality(0x400000)", sys(unix.SYS_PERSONALITY, 0x400000))
	set("personality(query)", sys(unix.SYS_PERSONALITY, 0xffffffff))
	out, err := exec.Command("/proc/self/exe", helperArg, "traceme").Output()
	if err != nil {
		res["ptrace(TRACEME)"] = "child: " + errName(err)
	} else {
		res["ptrace(TRACEME)"] = strings.TrimSpace(string(out))
	}
	keys := make([]string, 0, len(res))
	for k := range res {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%s %s\n", k, res[k])
	}
	return 0
}

func helperTraceme([]string) int {
	_, _, e := unix.RawSyscall(unix.SYS_PTRACE, unix.PTRACE_TRACEME, 0, 0)
	fmt.Println(errnoName(e))
	return 0
}

// helperGoIO starts 50 goroutines doing file I/O in args[0], then a child.
func helperGoIO(args []string) int {
	dir := args[0]
	var wg sync.WaitGroup
	errs := make(chan error, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := filepath.Join(dir, fmt.Sprintf("g%d", i))
			data := []byte(strings.Repeat(fmt.Sprint(i), 4096))
			for j := 0; j < 20; j++ {
				if err := os.WriteFile(p, data, 0o644); err != nil {
					errs <- err
					return
				}
				b, err := os.ReadFile(p)
				if err != nil || string(b) != string(data) {
					errs <- fmt.Errorf("read back %s: %v", p, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		fmt.Println("error:", err)
		return 1
	}
	out, err := exec.Command("/bin/sh", "-c", "echo child-ok").Output()
	if err != nil {
		fmt.Println("child:", err)
		return 1
	}
	fmt.Printf("goroutines-ok threads=%d %s", threadCount(), out)
	return 0
}

func threadCount() int {
	b, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Threads:"); ok {
			var n int
			fmt.Sscan(v, &n)
			return n
		}
	}
	return 0
}

// helperNoatimeRead reads args[0] the way some tools do: with O_NOATIME
// first, without it when that is refused. It prints what the first try gave.
func helperNoatimeRead(args []string) int {
	fd, err := unix.Open(args[0], unix.O_RDONLY|unix.O_NOATIME|unix.O_CLOEXEC, 0)
	fmt.Println("noatime", errName(err))
	if err != nil {
		if fd, err = unix.Open(args[0], unix.O_RDONLY|unix.O_CLOEXEC, 0); err != nil {
			fmt.Println("open", errName(err))
			return 1
		}
	}
	buf := make([]byte, 4096)
	n, err := unix.Read(fd, buf)
	unix.Close(fd)
	fmt.Printf("read %d %s\n", n, errName(err))
	return 0
}

// ---------------------------------------------------------------------------
// Through the sandbox.

// helperSpec is tk.spec(shell) with the test binary visible inside as $T.
func helperSpec(t *testing.T, tk *task, shell string) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		t.Fatal(err)
	}
	s := tk.spec(shell)
	s.ReadOnly = []string{filepath.Dir(exe)}
	s.Env = append(s.Env, "T="+exe, "H="+helperArg)
	return s
}

func noSeccomp(t *testing.T) {
	t.Setenv("DEJAMO_NO_SECCOMP", "1")
}

const seccompLines = `grep '^Seccomp:' /proc/$$/status | tr -d '\t'
grep '^Seccomp:' /proc/self/status | tr -d '\t'
sh -c "sh -c \"grep '^Seccomp:' /proc/self/status | tr -d '\t'; grep '^Seccomp_filters:' /proc/self/status | tr -d '\t'\""`

// The shell, a child and a grandchild run under the filter.
func TestSeccompMode(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	out := mustRun(t, r, tk.spec(seccompLines))
	want := []string{"Seccomp:2", "Seccomp:2", "Seccomp:2", "Seccomp_filters:1"}
	if got := lines(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Without the filter a task can hide what it read, so the level that goes
// into its results is not "ns", which is what the default policy asks of CI.
func TestUnfilteredSandboxHasItsOwnName(t *testing.T) {
	r := nsOrSkip(t)
	if got := r.Name(); got != "ns" {
		t.Fatalf("with the filter: %q", got)
	}
	if !Namespaced(r) {
		t.Fatal("not namespaced with the filter")
	}
	noSeccomp(t)
	if got := r.Name(); got != "ns-nofilter" {
		t.Fatalf("without the filter: %q", got)
	}
	if !Namespaced(r) {
		t.Fatal("not namespaced without the filter")
	}
}

// DEJAMO_NO_SECCOMP=1 in the caller switches the filter off.
func TestSeccompOff(t *testing.T) {
	r := nsOrSkip(t)
	if b, _ := os.ReadFile("/proc/self/status"); !strings.Contains(string(b), "Seccomp:\t0") {
		t.Skip("the test process itself is filtered")
	}
	noSeccomp(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	o := run(t, r, tk.spec(seccompLines))
	if o.err != nil || o.res.Exit != 0 || o.stderr != "" {
		t.Fatalf("%+v %v stderr %q", o.res, o.err, o.stderr)
	}
	want := []string{"Seccomp:0", "Seccomp:0", "Seccomp:0", "Seccomp_filters:0"}
	if got := lines(o.stdout); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func parseResults(t *testing.T, out string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, l := range lines(out) {
		k, v, _ := strings.Cut(l, " ")
		m[k] = v
	}
	return m
}

// Each denied class fails with its errno and the task carries on.
func TestSeccompDenied(t *testing.T) {
	r := nsOrSkip(t)
	tk := newTask(t, map[string]string{"a.txt": "a"}, []string{"**"})
	sh := `"$T" "$H" syscalls a.txt && echo survived`
	got := parseResults(t, mustRun(t, r, helperSpec(t, tk, sh)))
	want := map[string]string{
		"mount":                 "EPERM",
		"unshare(NEWNS)":        "EPERM",
		"unshare(NEWUSER)":      "EPERM",
		"clone(NEWUSER)":        "EPERM",
		"clone(NEWNET)":         "EPERM",
		"clone(plain)":          "OK",
		"clone3":                "ENOSYS",
		"setns":                 "EPERM",
		"bpf":                   "EPERM",
		"perf_event_open":       "EPERM",
		"userfaultfd":           "EPERM",
		"keyctl":                "EPERM",
		"io_uring_setup":        "ENOSYS",
		"openat(NOATIME)":       "EPERM",
		"openat(plain)":         "OK",
		"openat2":               "ENOSYS",
		"fcntl(SETFL,NOATIME)":  "EPERM",
		"fcntl(SETFL,NONBLOCK)": "OK",
		"ioctl(FICLONE)":        errnoName(unix.EOPNOTSUPP), // the same number as ENOTSUP on Linux
		"ioctl(TIOCSTI)":        "EPERM",
		"ioctl(TIOCLINUX)":      "EPERM",
		"copy_file_range":       "ENOSYS",
		"personality(0x400000)": "EPERM",
		"personality(query)":    "OK",
		"ptrace(TRACEME)":       "OK",
		"survived":              "",
	}
	if _, ok := got["survived"]; !ok {
		t.Error("the task did not survive its denied calls")
	}
	delete(got, "survived")
	delete(want, "survived")
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %q, want %q", k, got[k], w)
		}
	}
	// The same calls without the filter: where the kernel answers
	// differently, the answer above came from the filter.
	noSeccomp(t)
	native := parseResults(t, mustRun(t, r, helperSpec(t, tk, sh)))
	delete(native, "survived")
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "  %-24s filtered %-10s unfiltered %s\n", k, got[k], native[k])
	}
	t.Logf("results:\n%s", b.String())
	for _, k := range []string{"clone3", "setns", "keyctl", "openat(NOATIME)", "openat2", "fcntl(SETFL,NOATIME)",
		"ioctl(FICLONE)", "ioctl(TIOCSTI)", "ioctl(TIOCLINUX)", "copy_file_range", "personality(0x400000)", "unshare(NEWUSER)", "perf_event_open"} {
		if native[k] == got[k] {
			t.Errorf("%s: %s with and without the filter: the test does not show the filter at work", k, got[k])
		}
	}
}

// Ordinary programs still work under the filter.
func TestSeccompPrograms(t *testing.T) {
	r := nsOrSkip(t)
	have := func(name string) bool { _, err := exec.LookPath(name); return err == nil }
	cases := []struct {
		name, need, shell, want string
	}{
		{"pipeline", "", `seq 1 2000 | sort -rn | grep 9 | head -3 | tr '\n' ' ' | sed 's/ $//'; echo; cat a.txt | tr a-z A-Z | wc -c`, "1999 1998 1997\n5"},
		{"cp", "", `head -c 3000000 /dev/urandom > /tmp/big && cp /tmp/big /tmp/c1 && cp --reflink=auto /tmp/big /tmp/c2 && cmp /tmp/big /tmp/c1 && cmp /tmp/big /tmp/c2 && cp a.txt /tmp/a && cat /tmp/a`, "alpha"},
		{"tar", "tar", `tar -cf /tmp/x.tar . && mkdir /tmp/ex && tar -xf /tmp/x.tar -C /tmp/ex && cat /tmp/ex/sub/b.txt && tar -czf /tmp/x.tgz . && tar -tzf /tmp/x.tgz | sort | tr '\n' ' '`, "beta./ ./a.txt ./sub/ ./sub/b.txt"},
		{"find-grep", "", `find . -type f | sort | tr '\n' ' '; echo; grep -r beta . `, "./a.txt ./sub/b.txt \n./sub/b.txt:beta"},
		{"git", "git", `git --version >/dev/null && cd /tmp && git init -q g && cd g && git config user.email t@example.com && git config user.name t && echo x > f && git add f && git commit -qm m && git log --oneline | wc -l && git status --porcelain | wc -l`, "1\n0"},
		{"python3", "python3", `python3 -c '
import threading, subprocess, concurrent.futures
r = []
t = threading.Thread(target=lambda: r.append(open("a.txt").read())); t.start(); t.join()
with concurrent.futures.ThreadPoolExecutor(8) as ex: s = sum(ex.map(lambda i: i, range(100)))
print(r[0], s, subprocess.run(["sh", "-c", "echo sub"], capture_output=True, text=True).stdout.strip(), subprocess.check_output(["true"]) == b"")'`, "alpha 4950 sub True"},
		{"go", "", `"$T" "$H" goio /tmp | sed 's/threads=[0-9]*/threads=N/'`, "goroutines-ok threads=N child-ok"},
		{"node", "node", `node -e '
const fs = require("fs"), cp = require("child_process"), { Worker } = require("worker_threads");
const a = fs.readFileSync("a.txt", "utf8");
fs.promises.readFile("sub/b.txt", "utf8").then(b => {
  const sub = cp.spawnSync("sh", ["-c", "echo sub"]).stdout.toString().trim();
  const w = new Worker("require(\"worker_threads\").parentPort.postMessage(require(\"fs\").readFileSync(\"a.txt\",\"utf8\").length)", { eval: true });
  w.on("message", n => { console.log(a, b, sub, n); });
});'`, "alpha beta sub 5"},
		{"npm", "npm", `npm --version >/dev/null && echo ok`, "ok"},
		// glibc's pthread_create and posix_spawn try clone3 first.
		{"clone3-fallback", "strace", `strace -f -o /tmp/st -e trace=clone,clone3 python3 -c 'import threading, subprocess; t = threading.Thread(target=print); t.start(); t.join(); subprocess.run(["true"])' >/dev/null &&
grep -q 'clone3(.*= -1 ENOSYS' /tmp/st && grep -q 'clone(.*CLONE_THREAD' /tmp/st && grep -vq ENOSYS /tmp/st && echo fallback-ok`, "fallback-ok"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.need != "" && !have(c.need) {
				t.Skipf("%s not installed", c.need)
			}
			tk := newTask(t, map[string]string{"a.txt": "alpha", "sub/b.txt": "beta"}, []string{"**"})
			o := run(t, r, helperSpec(t, tk, c.shell))
			if o.err != nil || o.res.Exit != 0 || strings.TrimSpace(o.stdout) != c.want {
				t.Fatalf("exit %d err %v\nstdout %q\nwant   %q\nstderr:\n%s", o.res.Exit, o.err, o.stdout, c.want, o.stderr)
			}
			if o.stderr != "" {
				t.Logf("stderr:\n%s", o.stderr)
			}
		})
	}
}

// Reads stay visible to the tracker through the filter.
func TestSeccompTracking(t *testing.T) {
	r := nsOrSkip(t)
	files := map[string]string{"a.txt": "a", "b.txt": "b", "c.txt": "c", "d.txt": "d"}
	probe := func(tk *task) []string {
		t.Helper()
		u, err := tk.view.Probe()
		if err != nil {
			t.Fatal(err)
		}
		return u.Read
	}
	tk := newTask(t, files, []string{"**"})
	out := mustRun(t, r, helperSpec(t, tk, `"$T" "$H" noatime-read b.txt; cat a.txt >/dev/null; cp --reflink=auto c.txt /tmp/c`))
	if got := lines(out); !reflect.DeepEqual(got, []string{"noatime EPERM", "read 1 OK"}) {
		t.Fatalf("helper: %q", got)
	}
	if got, want := probe(tk), []string{"a.txt", "b.txt", "c.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read %q, want %q", got, want)
	}
	// Without the filter the same program hides its read: what the filter
	// is for.
	noSeccomp(t)
	tk = newTask(t, files, []string{"**"})
	out = mustRun(t, r, helperSpec(t, tk, `"$T" "$H" noatime-read b.txt; cat a.txt >/dev/null`))
	t.Logf("without the filter: %q, read %q", lines(out), probe(tk))
}
