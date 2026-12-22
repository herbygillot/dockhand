package testsupport

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Worker is a stand-in for a detached worker: a shell script that touches
// Started once it runs and then sleeps longer than DetachedLeavesNoDescriptor
// waits, so the worker still runs when the command that started it has
// returned.
type Worker struct {
	Script, Started string
}

// NewWorker writes the stand-in under a temporary directory.
func NewWorker(t *testing.T) Worker {
	t.Helper()
	dir := t.TempDir()
	w := Worker{Script: filepath.Join(dir, "worker"), Started: filepath.Join(dir, "started")}
	WriteExecutable(t, w.Script, "#!/bin/sh\ntouch '"+w.Started+"'\nexec sleep 5\n")
	return w
}

// DetachedLeavesNoDescriptor holds the write end of a pipe open across
// exec, as a wrapper's lock is held through `flock <file> dockhand ...`,
// runs start, which detaches worker, and then closes its own end: the
// pipe's reader sees end of file at once, while the worker still runs, so
// the worker holds nothing the command was started with (#396). It must
// not run beside other tests that start processes, which would inherit the
// pipe too, so a caller doesn't call t.Parallel.
func DetachedLeavesNoDescriptor(t *testing.T, worker Worker, start func() (int, error)) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	// os.Pipe's ends are close-on-exec; an inherited descriptor isn't.
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, w.Fd(), syscall.F_SETFD, 0)
	if errno != 0 {
		_ = w.Close()
		t.Fatalf("clearing close-on-exec: %v", errno)
	}
	pid, err := start()
	closed := w.Close()
	require.NoError(t, err)
	require.NoError(t, closed)
	eof := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(r)
		eof <- err
	}()
	// The wait is shorter than the worker's sleep, so a worker holding the
	// pipe for its life fails here rather than closing it on exit.
	select {
	case err := <-eof:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("the pipe stayed open after the command returned: the detached worker holds a descriptor it was started with")
	}
	// This wait is generous: under the gate's load a worker took past 5s
	// to start.
	require.Eventually(t, func() bool {
		_, err := os.Stat(worker.Started)
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "the worker ran")
	if pid > 0 {
		require.NoError(t, syscall.Kill(pid, 0), "the worker still runs")
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
}
