package serve

import (
	"testing"

	"github.com/herbygillot/dockhand/internal/testsupport"
)

// The launchctl reload serve detaches, rewriting an agent that named
// --git, holds none of serve's descriptors (#396). Not parallel: another
// test's child would inherit the pipe too.
func TestServesDetachedReloadHoldsNoInheritedDescriptor(t *testing.T) {
	worker := testsupport.NewWorker(t)
	testsupport.DetachedLeavesNoDescriptor(t, worker, func() (int, error) {
		return 0, startDetached([]string{worker.Script})
	})
}
