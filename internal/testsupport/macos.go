package testsupport

import (
	"runtime"
	"testing"
)

// MacOnly skips a test off macOS, saying what in it needs a Mac. CI's
// Linux job runs the suite, where a test of what only a Mac does, such as
// a root build, skips (.github/workflows/ci.yml, "linux").
func MacOnly(t testing.TB, why string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("needs macOS: " + why)
	}
}
