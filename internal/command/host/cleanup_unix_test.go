//go:build darwin || linux

package host

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/engine"
)

// The cleanup and the drain dockhand starts itself are read as its own
// work by a migration's refusal, which tells the person they end by
// themselves rather than to kill them; a person's command isn't (#371).
func TestDockhandsOwnBackgroundWorkIsKnownByItsArguments(t *testing.T) {
	t.Parallel()
	options := engine.Options{Database: "/tmp/dockhand.db", Tree: "/tmp/ports"}
	program := "/opt/local/bin/dockhand"
	require.Equal(t, "dockhand's daily cleanup", engine.BackgroundWork(append([]string{program}, cleanupArgs(options)...)))
	require.Equal(t, "dockhand's run of the queue", engine.BackgroundWork(append([]string{program}, drainArgs(options)...)))
	for _, args := range [][]string{{program, "clean"}, {program, "serve"}, {program, "update", "--automatic"}, {program}, nil,
		{program, "serve", "--drain"}, {program, "serve", "--drain", "--no-notify", "--drain=false"}, {program, "clean", "--db", "x", "--automatic"}} {
		require.Empty(t, engine.BackgroundWork(args), "%q", args)
	}
}
