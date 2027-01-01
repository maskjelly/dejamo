package engine

// SetBeforeFreeze installs f to run between planning and the copy of the work
// tree, and returns a function that removes it.
func SetBeforeFreeze(f func()) (restore func()) {
	beforeFreeze = f
	return func() { beforeFreeze = nil }
}

// SetCopiesHideReads makes the engine believe that copies on the run's
// filesystem do or do not hide reads, and returns a function that undoes it.
func SetCopiesHideReads(hide bool) (restore func()) {
	old := copiesHideReads
	copiesHideReads = func(string) bool { return hide }
	return func() { copiesHideReads = old }
}
