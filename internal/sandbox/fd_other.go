//go:build !linux

package sandbox

// fdDir lists the descriptors of the calling process.
const fdDir = "/dev/fd"
