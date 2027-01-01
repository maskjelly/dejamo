//go:build linux && amd64

package sandbox

import "golang.org/x/sys/unix"

// nativeAudit is the only audit architecture the filter lets through. The
// i386 ABI (int 0x80) reports AUDIT_ARCH_I386 and is killed.
const nativeAudit = unix.AUDIT_ARCH_X86_64

// refuseX32 kills calls made through the x32 ABI, which share
// AUDIT_ARCH_X86_64 but set bit 30 of the call number.
const refuseX32 = true

// archRules are the rules for calls that exist on amd64 only.
func archRules() []rule {
	return []rule{
		denyIf("open", unix.SYS_OPEN, unix.EPERM, maskAny(1, unix.O_NOATIME)), // open(path, flags, mode)
		deny("iopl", unix.SYS_IOPL, unix.EPERM),
		deny("ioperm", unix.SYS_IOPERM, unix.EPERM),
		deny("modify_ldt", unix.SYS_MODIFY_LDT, unix.EPERM),
	}
}
