//go:build !linux

package sandbox

func newNamespaceRunner() (Runner, error) { return nil, ErrNoNamespaces }

// IsInit reports whether this process was started as a sandbox's init.
func IsInit(args []string) bool { return false }

// InitMain is the entry point of a sandbox's init process.
func InitMain(args []string) int { return 125 }
