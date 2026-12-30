package clean

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/command/cmdtest"
	"github.com/herbygillot/dockhand/internal/engine"
	"github.com/herbygillot/dockhand/internal/filelock"
)

// Once a command's own work is done, it starts automatic cleanup apart from
// itself when a day has passed since the last (decision 36); clean
// --automatic is that pass, and the next command the same day starts none.
// cleanup.automatic = false starts none at all.
func TestACommandStartsCleanupWhenItIsDue(t *testing.T) {
	t.Parallel()
	w := cmdtest.NewWorld(t)
	var started []engine.Options
	cmdtest.Hosted(t).StartCleanup = func(options engine.Options) error {
		started = append(started, options)
		return nil
	}

	_, _, err := cmdtest.Dockhand(t, "status")
	require.NoError(t, err)
	require.Len(t, started, 1, "never cleaned")
	require.Equal(t, filepath.Join(w.Home, ".dockhand", "dockhand.db"), started[0].Database)

	out, _, err := cmdtest.Dockhand(t, "clean", "--automatic")
	require.NoError(t, err)
	require.Contains(t, out, " cleaning up: 24h0m0s since the last\n")
	require.Contains(t, out, "  removed 0 items\n")
	require.Len(t, started, 1, "clean doesn't start another")
	out, _, err = cmdtest.Dockhand(t, "clean", "--automatic")
	require.NoError(t, err)
	require.Empty(t, out, "not due again the same day")

	_, _, err = cmdtest.Dockhand(t, "status")
	require.NoError(t, err)
	require.Len(t, started, 1, "not again the same day")

	require.NoError(t, os.Remove(cmdtest.CleanupStamp(t, w.Home)))
	require.NoError(t, os.WriteFile(filepath.Join(w.Home, ".dockhand", "config.toml"), []byte("[cleanup]\nautomatic = false\n"), 0o644))
	_, _, err = cmdtest.Dockhand(t, "status")
	require.NoError(t, err)
	require.Len(t, started, 1, "turned off")
}

// A fork that refused this Mac is said in one line, its branches not
// counted as kept, where "kept 515" read as alarming after a reboot left
// no SSH key loaded.
func TestAnUnreachedForkIsOneLine(t *testing.T) {
	t.Parallel()
	steps := []engine.CleanStep{{Kind: engine.CleanFork, Kept: "it could not be read", Unreached: true}, {Kind: engine.CleanFork, Kept: "it could not be read", Unreached: true}, {Kind: engine.CleanWorktree, Done: true}}
	require.Equal(t, "Removed 1 worktree; your fork couldn't be reached (is your SSH key loaded? ssh-add -l lists the agent's keys), so 2 fork branches weren't looked at.",
		cleanedWords([]engine.CleanBranch{{Steps: steps}}, nil))
}

// clean --caches clears the port index cache past its size and age, says
// what it removed and the space freed, and removes no branches; --plan
// says what it would remove; another dockhand's environment is named and
// left (#415).
func TestCleanCachesClearsThePortIndexCache(t *testing.T) {
	t.Parallel()
	cmdtest.NewWorld(t)
	cache := t.TempDir()
	cmdtest.Setenv(t, "DOCKHAND_INDEX_CACHE", cache)
	// The cache is the user's: no checkout is needed.
	cmdtest.Setenv(t, "MACPORTS_TREE", "")
	environment := func(name string) (string, []string) {
		profile := filepath.Join(cache, strings.Repeat(name, 64))
		require.NoError(t, os.MkdirAll(profile, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(profile, "cache.lock"), nil, 0o600))
		var generations []string
		for i := range 12 {
			path := filepath.Join(profile, "generations", fmt.Sprintf("%040x", i+1))
			require.NoError(t, os.MkdirAll(path, 0o700))
			// Sparse: the cache's size is its files' length.
			require.NoError(t, os.WriteFile(filepath.Join(path, "PortIndex"), nil, 0o600))
			require.NoError(t, os.Truncate(filepath.Join(path, "PortIndex"), 50_000_000))
			at := time.Now().Add(-time.Duration(i+2) * time.Hour)
			require.NoError(t, os.Chtimes(path, at, at))
			generations = append(generations, path)
		}
		return profile, generations
	}
	_, generations := environment("a")
	busy, held := environment("b")
	lock, err := filelock.Acquire(t.Context(), filepath.Join(busy, "cache.lock"), filelock.Shared)
	require.NoError(t, err)
	defer lock.Close()

	out, _, err := cmdtest.Dockhand(t, "clean", "--caches", "--plan")
	require.NoError(t, err)
	out = strings.Join(strings.Fields(out), " ")
	require.Contains(t, out, "Would remove 2 indexes from the port index cache, freeing 100 MB.")
	require.Contains(t, out, "Left "+busy+": another dockhand is using it")
	require.Contains(t, out, "Nothing was removed (--plan).")
	for _, path := range append(generations, held...) {
		require.DirExists(t, path)
	}

	out, _, err = cmdtest.Dockhand(t, "clean", "--caches")
	require.NoError(t, err)
	out = strings.Join(strings.Fields(out), " ")
	require.Contains(t, out, "Removed 2 indexes from the port index cache, freeing 100 MB.")
	for _, path := range generations[:10] {
		require.DirExists(t, path)
	}
	for _, path := range generations[10:] {
		require.NoDirExists(t, path)
	}
	for _, path := range held {
		require.DirExists(t, path)
	}

	for _, flag := range []string{"--closed", "--delete=false", "--merged=false", "-b=jq"} {
		_, _, err = cmdtest.Dockhand(t, "clean", "--caches", flag)
		require.ErrorContains(t, err, "takes no branches", flag)
	}
}
