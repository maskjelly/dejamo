//go:build !linux

package view

// copiesHideReads is a Linux question. On macOS a clone (clonefile(2), cp -c)
// also copies without reading; that is a known gap, documented in
// docs/limits.md, because ordinary tools do not clone unless asked to.
func copiesHideReads(dir string) bool { return false }
