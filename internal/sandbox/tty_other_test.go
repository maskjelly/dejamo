//go:build !linux

package sandbox

import "testing"

// testRunners are the runners this machine has: the view runner only.
func testRunners(t *testing.T) []namedRunner {
	return []namedRunner{{"view", viewRunner{}}}
}
