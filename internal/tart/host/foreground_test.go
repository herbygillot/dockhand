package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/herbygillot/dockhand/internal/subprocess"
	"github.com/herbygillot/dockhand/internal/tart"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

// A launch lock reaches `tart run` after dockhand has detached a worker,
// which marks close-on-exec the descriptors it inherited: the lock is one
// dockhand opened and hands on purpose, carried under the context or held
// by a foreground VM, and isn't touched (#396).
func TestALaunchLockStillReachesTartRunAfterADetach(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.lock")
	require.NoError(t, os.WriteFile(path, []byte("launch lock\n"), 0o600))
	lock, err := filelock.TryAcquire(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = filelock.Release(lock) })
	_, err = subprocess.Detach(exec.Command("/usr/bin/true"))
	require.NoError(t, err)
	executable := filepath.Join(dir, "tart")
	testsupport.WriteExecutable(t, executable, "#!/bin/sh\n[ \"$1\" = run ] || exit 9\ncat <&3 > \"$TART_HOME/seen\"\n")
	client := tart.Client{Env: os.Environ(), Executable: executable}

	t.Run("carried", func(t *testing.T) {
		client := client
		client.Home = t.TempDir()
		_, err := client.Run(filelock.Carry(t.Context(), lock), tart.RunOptions{}, "run", "vm")
		require.NoError(t, err)
		seen, err := os.ReadFile(filepath.Join(client.Home, "seen"))
		require.NoError(t, err)
		require.Equal(t, "launch lock\n", string(seen))
	})
	t.Run("held by a foreground VM", func(t *testing.T) {
		client := client
		client.Home = t.TempDir()
		_, err := lock.Seek(0, 0)
		require.NoError(t, err)
		run, err := Machine{Client: client}.StartForeground("vm", lock)
		require.NoError(t, err)
		<-run.Done()
		require.NoError(t, run.Err())
		seen, err := os.ReadFile(filepath.Join(client.Home, "seen"))
		require.NoError(t, err)
		require.Equal(t, "launch lock\n", string(seen))
	})
}
