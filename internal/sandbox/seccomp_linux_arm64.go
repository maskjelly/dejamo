//go:build linux && arm64

package sandbox

import "golang.org/x/sys/unix"

// nativeAudit is the only audit architecture the filter lets through. A
// 32-bit ARM program (AUDIT_ARCH_ARM, on CPUs that run them) is killed.
const nativeAudit = unix.AUDIT_ARCH_AARCH64

// refuseX32 is an amd64 matter.
const refuseX32 = false

// archRules are the rules for calls that exist on arm64 only: none. arm64
// has no open, iopl, ioperm or modify_ldt; every call in commonRules exists.
func archRules() []rule { return nil }
