package portindex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/stretchr/testify/require"
)

func TestCacheRetentionSkipsBusyEnvironmentsAndPreservesSeedsRecentOrUnknownPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	busy := filepath.Join(root, strings.Repeat("a", 64))
	lock, err := filelock.Acquire(t.Context(), filepath.Join(busy, cacheLockName), filelock.Shared)
	require.NoError(t, err)
	t.Cleanup(func() { lock.Close() })
	old := time.Now().Add(-30 * 24 * time.Hour)
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	tree := strings.Repeat("c", 40)
	latest := strings.Repeat("d", 40)
	recent := strings.Repeat("e", 40)
	mkdir := func(profile string, names ...string) []string {
		var paths []string
		for _, name := range names {
			path := filepath.Join(profile, name)
			require.NoError(t, os.MkdirAll(path, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(path, "PortIndex"), []byte("content"), 0600))
			require.NoError(t, os.Chtimes(path, old, old))
			paths = append(paths, path)
		}
		return paths
	}
	busyEntries := mkdir(busy, generationsDirectory+"/"+tree)

	current := filepath.Join(root, strings.Repeat("f", 64))
	idle, err := filelock.Acquire(t.Context(), filepath.Join(current, cacheLockName), filelock.Shared)
	require.NoError(t, err)
	idle.Close()
	require.NoError(t, os.WriteFile(filepath.Join(current, latestFileName), []byte(latest+"\n"), 0600))
	removable := mkdir(current, generationsDirectory+"/"+tree, generationsDirectory+"/.index-stale", ".mirror-seed-stale")
	kept := mkdir(current, generationsDirectory+"/"+latest)
	require.NoError(t, os.MkdirAll(filepath.Join(current, generationsDirectory, recent), 0700))
	unknown := filepath.Join(current, "unexpected")
	require.NoError(t, os.MkdirAll(unknown, 0700))
	require.NoError(t, os.Chtimes(unknown, old, old))

	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "keep"), nil, 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(current, generationsDirectory, strings.Repeat("9", 40))))

	preview, err := Collect(t.Context(), root, Retention{Before: cutoff, Now: time.Now()}, true)
	require.NoError(t, err)
	var previewed []string
	require.Equal(t, []string{busy}, preview.Busy)
	for _, item := range preview.Removed {
		require.False(t, item.Completed)
		previewed = append(previewed, item.Path)
	}
	require.ElementsMatch(t, removable, previewed)
	for _, path := range append(removable, busyEntries...) {
		require.DirExists(t, path)
	}

	removed, err := Collect(t.Context(), root, Retention{Before: cutoff, Now: time.Now()}, false)
	require.NoError(t, err)
	var completed []string
	for _, item := range removed.Removed {
		require.True(t, item.Completed)
		completed = append(completed, item.Path)
	}
	require.ElementsMatch(t, previewed, completed)
	for _, path := range removable {
		require.NoDirExists(t, path)
	}
	for _, path := range append(append(kept, busyEntries...), unknown, filepath.Join(current, generationsDirectory, recent)) {
		require.DirExists(t, path)
	}
	require.FileExists(t, filepath.Join(outside, "keep"))

	missing, err := Collect(t.Context(), filepath.Join(root, "missing"), Retention{Before: cutoff, Now: time.Now()}, false)
	require.NoError(t, err)
	require.Empty(t, missing.Removed)
	require.NoDirExists(t, filepath.Join(root, "missing"))
}

// boundFixture is one idle environment whose generations each take size
// bytes, used at the times given, newest first, and its latest, used long
// ago.
type boundFixture struct {
	root, profile, latest string
	generations           []string
}

func newBoundFixture(t *testing.T, size int, used ...time.Time) boundFixture {
	t.Helper()
	f := boundFixture{root: t.TempDir()}
	f.profile = filepath.Join(f.root, strings.Repeat("f", 64))
	idle, err := filelock.Acquire(t.Context(), filepath.Join(f.profile, cacheLockName), filelock.Shared)
	require.NoError(t, err)
	idle.Close()
	make := func(tree string, at time.Time) string {
		path := filepath.Join(f.profile, generationsDirectory, tree)
		require.NoError(t, os.MkdirAll(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "PortIndex"), make([]byte, size), 0600))
		require.NoError(t, os.Chtimes(path, at, at))
		return path
	}
	f.latest = make(strings.Repeat("d", 40), time.Now().Add(-10*24*time.Hour))
	require.NoError(t, os.WriteFile(filepath.Join(f.profile, latestFileName), []byte(strings.Repeat("d", 40)+"\n"), 0600))
	for i, at := range used {
		f.generations = append(f.generations, make(fmt.Sprintf("%040x", i+1), at))
	}
	return f
}

func hoursAgo(hours ...int) []time.Time {
	var times []time.Time
	for _, h := range hours {
		times = append(times, time.Now().Add(-time.Duration(h)*time.Hour))
	}
	return times
}

func removedPaths(c Collection) []string {
	var paths []string
	for _, item := range c.Removed {
		paths = append(paths, item.Path)
	}
	return paths
}

// Past the limit, the least recently used generations go, oldest first,
// down to the limit; the latest and the 8 most recently used stay
// whatever the size (#415).
func TestTheSizeLimitRemovesTheLeastRecentlyUsedDownToTheLimit(t *testing.T) {
	t.Parallel()
	// 12 generations used 2 to 13 hours ago, and the latest, 100 bytes each.
	f := newBoundFixture(t, 100, hoursAgo(2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13)...)
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 1000, Now: time.Now()}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, f.generations[9:], removedPaths(collected))
	require.Equal(t, int64(300), collected.Freed(false))
	for _, path := range append([]string{f.latest}, f.generations[:9]...) {
		require.DirExists(t, path)
	}

	// A limit below what the kept ones take keeps them all the same.
	f = newBoundFixture(t, 100, hoursAgo(2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13)...)
	collected, err = Collect(t.Context(), f.root, Retention{Limit: 1, Now: time.Now()}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, f.generations[8:], removedPaths(collected))
	for _, path := range append([]string{f.latest}, f.generations[:8]...) {
		require.DirExists(t, path)
	}
}

// A generation used within the hour is kept whatever the size, since a
// command may still be reading the files it was handed (#415).
func TestTheSizeLimitKeepsWhatWasUsedWithinTheHour(t *testing.T) {
	t.Parallel()
	recent := []time.Time{}
	for i := range 10 {
		recent = append(recent, time.Now().Add(-time.Duration(i+1)*time.Minute))
	}
	f := newBoundFixture(t, 100, append(recent, hoursAgo(2, 3, 4)...)...)
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 1, Now: time.Now()}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, f.generations[10:], removedPaths(collected))
	for _, path := range append([]string{f.latest}, f.generations[:10]...) {
		require.DirExists(t, path)
	}
}

// A plan says what the limit would remove and the space it would free,
// and removes nothing; a busy environment is named and left alone.
func TestASizePlanRemovesNothingAndABusyEnvironmentIsNamed(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t, 100, hoursAgo(2, 3, 4, 5, 6, 7, 8, 9, 10, 11)...)
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 1, Now: time.Now()}, true)
	require.NoError(t, err)
	require.ElementsMatch(t, f.generations[8:], removedPaths(collected))
	require.Equal(t, int64(200), collected.Freed(true))
	require.Zero(t, collected.Freed(false))
	for _, path := range f.generations {
		require.DirExists(t, path)
	}

	reader, err := filelock.Acquire(t.Context(), filepath.Join(f.profile, cacheLockName), filelock.Shared)
	require.NoError(t, err)
	defer reader.Close()
	collected, err = Collect(t.Context(), f.root, Retention{Limit: 1, Now: time.Now()}, false)
	require.NoError(t, err)
	require.Empty(t, collected.Removed)
	require.Equal(t, []string{f.profile}, collected.Busy)
	for _, path := range f.generations {
		require.DirExists(t, path)
	}
}

// The limit measures a generation's files by their length, so a sparse
// file counts whole, though the disk holds none of it (#415).
func TestTheSizeLimitMeasuresFilesByTheirLength(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	generation := filepath.Join(dir, "generation")
	require.NoError(t, os.MkdirAll(filepath.Join(generation, "nested"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(generation, "PortIndex"), nil, 0600))
	require.NoError(t, os.Truncate(filepath.Join(generation, "PortIndex"), 30_000_000))
	require.NoError(t, os.WriteFile(filepath.Join(generation, "nested", "PortIndex.quick"), []byte("12345"), 0600))
	require.NoError(t, os.Symlink(filepath.Join(generation, "PortIndex"), filepath.Join(generation, "link")))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	size, err := entrySize(root, "generation")
	require.NoError(t, err)
	require.Equal(t, int64(30_000_005), size)
}

// The latest takes its place among the eight most recently used, as a
// build's seeds are the latest and the recent ones together: used last,
// it leaves seven others kept by their place, not eight (#415).
func TestARecentLatestIsOneOfTheEight(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t, 100, hoursAgo(2, 3, 4, 5, 6, 7, 8, 9, 10)...)
	now := time.Now().Add(-time.Hour - time.Minute)
	require.NoError(t, os.Chtimes(f.latest, now, now))
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 1, Now: time.Now()}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, f.generations[7:], removedPaths(collected))
	require.DirExists(t, f.latest)
}

// What a build left that didn't finish counts toward the limit, and goes
// first: under the exclusive lock no build is running (#415).
func TestLeftoverBuildsCountAndGoFirst(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t, 100, hoursAgo(2, 3, 4)...)
	var leftovers []string
	for _, name := range []string{generationsDirectory + "/.index-1", ".mirror-seed-1"} {
		path := filepath.Join(f.profile, name)
		require.NoError(t, os.MkdirAll(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "PortIndex"), make([]byte, 300), 0600))
		leftovers = append(leftovers, path)
	}
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 500, Now: time.Now()}, false)
	require.NoError(t, err)
	require.ElementsMatch(t, leftovers, removedPaths(collected))
	for _, path := range append([]string{f.latest}, f.generations...) {
		require.DirExists(t, path)
	}
}

// A latest that is a link counts for nothing, so what it points at
// elsewhere can't push this environment's generations out (#415).
func TestALinkedLatestCountsForNothing(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t, 100, hoursAgo(2, 3, 4)...)
	elsewhere := filepath.Join(t.TempDir(), "big")
	require.NoError(t, os.MkdirAll(elsewhere, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "PortIndex"), make([]byte, 1000), 0600))
	require.NoError(t, os.RemoveAll(f.latest))
	require.NoError(t, os.Symlink(elsewhere, f.latest))
	collected, err := Collect(t.Context(), f.root, Retention{Limit: 300, Now: time.Now()}, false)
	require.NoError(t, err)
	require.Empty(t, collected.Removed)
	require.DirExists(t, elsewhere)
}
