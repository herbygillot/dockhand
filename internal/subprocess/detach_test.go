package subprocess

import (
	"os/exec"
	"testing"

	"github.com/herbygillot/dockhand/internal/testsupport"
)

// A detached worker holds none of the descriptors its starter inherited:
// a wrapper's lock ends with the command, not the worker (#396). Not
// parallel: another test's child would inherit the pipe too.
func TestADetachedWorkerHoldsNoInheritedDescriptor(t *testing.T) {
	worker := testsupport.NewWorker(t)
	testsupport.DetachedLeavesNoDescriptor(t, worker, func() (int, error) {
		return Detach(exec.Command(worker.Script))
	})
}
