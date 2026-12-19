//go:build darwin || linux

package host

import (
	"path/filepath"
	"testing"

	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

// The daily cleanup and the queue's drain dockhand detaches hold none of
// the descriptors the command that started them was given: ship's
// cleanup held a flock wrapper's lock for ten minutes after ship
// returned, and check -d's drain for the whole check (#396). Not
// parallel: another test's child would inherit the pipe too.
func TestDetachedCleanupAndDrainHoldNoInheritedDescriptor(t *testing.T) {
	worker := testsupport.NewWorker(t)
	was := dockhandExecutable
	dockhandExecutable = func() (string, error) { return worker.Script, nil }
	t.Cleanup(func() { dockhandExecutable = was })
	options := engine.Options{Database: filepath.Join(t.TempDir(), "dockhand.db"), Tree: t.TempDir()}
	t.Run("cleanup", func(t *testing.T) {
		testsupport.DetachedLeavesNoDescriptor(t, worker, func() (int, error) { return 0, startCleanup(options) })
	})
	worker = testsupport.NewWorker(t)
	dockhandExecutable = func() (string, error) { return worker.Script, nil }
	t.Run("drain", func(t *testing.T) {
		testsupport.DetachedLeavesNoDescriptor(t, worker, func() (int, error) { return startDrain(options) })
	})
}
