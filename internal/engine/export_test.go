package engine

// SetBeforeFreeze installs f to run between planning and the copy of the work
// tree, and returns a function that removes it.
func SetBeforeFreeze(f func()) (restore func()) {
	beforeFreeze = f
	return func() { beforeFreeze = nil }
}
