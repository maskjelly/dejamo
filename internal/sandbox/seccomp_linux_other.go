//go:build linux && !amd64 && !arm64

package sandbox

// No table exists for this architecture: taskFilter fails, so the sandbox
// refuses to run tasks (unless DEJAMO_NO_SECCOMP=1) rather than run them
// unfiltered.
const nativeAudit = 0

const refuseX32 = false

func archRules() []rule { return nil }
