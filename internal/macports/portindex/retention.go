package portindex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/prose"
)

// SizeLimit is how much of the disk one indexing environment's
// generations may take: about 17 generations of today's whole tree. A
// generation outside the latest and the recent ones never seeds a build,
// so asking for its tree again costs one incremental build.
const SizeLimit int64 = 500_000_000

// inUse is how long after its last use a generation is kept whatever the
// size: a command goes on reading a generation's files after the cache's
// lock is released, for seconds where it looks names up or packs them.
const inUse = time.Hour

// Retention is which generations a collection takes.
type Retention struct {
	// Before removes a generation, and a leftover build directory, last
	// used before it, except the latest. Zero removes none by age.
	Before time.Time
	// Limit removes the least recently used generations until an
	// environment's take no more than it, except the latest, the recent
	// ones a build may seed from, and any used within the hour before Now.
	// Zero or less removes none by size.
	Limit int64
	// Now is when the hour of use is counted back from.
	Now time.Time
}

// Bounded is the cache's retention as cleanup applies it at now: the age
// rule for after, and the size limit.
func Bounded(after time.Duration, now time.Time) Retention {
	return Retention{Before: now.Add(-after), Limit: SizeLimit, Now: now}
}

// CacheRemoval is one directory a collection removed, or would remove, and
// the space its files took.
type CacheRemoval struct {
	Path      string
	Size      int64
	Completed bool
}

// Collection is what one collection removed, or would remove, and the
// environments it passed over because another dockhand was using them.
type Collection struct {
	Removed []CacheRemoval
	Busy    []string
}

// Freed is the space the completed removals took, or, of a plan, that
// they would free.
func (c Collection) Freed(planned bool) int64 {
	var freed int64
	for _, item := range c.Removed {
		if item.Completed || planned {
			freed += item.Size
		}
	}
	return freed
}

// Collect removes generations and leftover build directories under each
// environment's exclusive lock, as keep says, so nothing is taken from an
// active reader or builder. Busy environments are passed over and named.
// The latest seed is retained regardless of age or size. Neither previews
// nor absent caches create paths.
func Collect(ctx context.Context, directory string, keep Retention, dry bool) (Collection, error) {
	var result Collection
	root, err := os.OpenRoot(directory)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer root.Close()
	profiles, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return result, err
	}
	for _, profile := range profiles {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !profile.IsDir() || !cacheHash(profile.Name()) {
			continue
		}
		lock, err := lockProfile(ctx, filepath.Join(directory, profile.Name()))
		if errors.Is(err, filelock.ErrBusy) {
			result.Busy = append(result.Busy, filepath.Join(directory, profile.Name()))
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return result, err
		}
		entries, err := collectProfile(ctx, root, profile.Name(), directory, keep, dry)
		lock.Close()
		result.Removed = append(result.Removed, entries...)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// pruneAfterBuild holds an environment to the size limit once a build in
// it is done, where no other dockhand is using it: the cache's shared lock
// released, its exclusive one tried without a wait. A busy environment is
// left for the next build or the daily cleanup.
func pruneAfterBuild(ctx context.Context, profile string, limit int64) {
	lock, err := lockProfile(ctx, profile)
	if err != nil {
		if errors.Is(err, filelock.ErrBusy) {
			progress.VerboseReport(ctx, "Left the PortIndex cache's old indexes: another dockhand is using it")
		}
		return
	}
	defer lock.Close()
	root, err := os.OpenRoot(filepath.Dir(profile))
	if err != nil {
		return
	}
	defer root.Close()
	removed, err := collectProfile(ctx, root, filepath.Base(profile), filepath.Dir(profile), Retention{Limit: limit, Now: time.Now()}, false)
	collected := Collection{Removed: removed}
	if n := len(removed); n > 0 {
		progress.VerboseReport(ctx, "Removed %s from the PortIndex cache (%s), past its %s", prose.Plural(n, "old index"), prose.Bytes(collected.Freed(false)), prose.Bytes(limit))
	}
	if err != nil {
		progress.VerboseReport(ctx, "Couldn't clear the PortIndex cache of old indexes: %v", err)
	}
}

// lockProfile takes the environment's exclusive lock.
func lockProfile(ctx context.Context, profile string) (*os.File, error) {
	return filelock.TryExisting(ctx, filepath.Join(profile, cacheLockName), filelock.Exclusive)
}

// kept is a generation the size limit weighs: where it is, when it was
// last used, and the space its files take.
type kept struct {
	path   string
	used   time.Time
	size   int64
	latest bool
}

func collectProfile(ctx context.Context, root *os.Root, profile, directory string, keep Retention, dry bool) ([]CacheRemoval, error) {
	var result []CacheRemoval
	latest := ""
	if data, err := fs.ReadFile(root.FS(), profile+"/"+latestFileName); err == nil {
		if value := strings.TrimSpace(string(data)); git.ValidObjectID(value) {
			latest = value
		}
	}
	remove := func(path string, size int64) error {
		item := CacheRemoval{Path: filepath.Join(directory, filepath.FromSlash(path)), Size: size}
		result = append(result, item)
		if dry {
			return nil
		}
		if err := root.RemoveAll(path); err != nil {
			return err
		}
		result[len(result)-1].Completed = true
		return nil
	}
	var generations, leftovers []kept
	err := fs.WalkDir(root.FS(), profile, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || path == profile {
			return nil
		}
		parts := strings.Split(strings.TrimPrefix(path, profile+"/"), "/")
		if !cacheEntry(parts) {
			if cacheContainer(parts) {
				return nil
			}
			return fs.SkipDir
		}
		if len(parts) == 2 && parts[0] == generationsDirectory && parts[1] == latest {
			return fs.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size, err := entrySize(root, path)
		if err != nil {
			return err
		}
		if !keep.Before.IsZero() && !info.ModTime().After(keep.Before) {
			if err := remove(path, size); err != nil {
				return err
			}
			return fs.SkipDir
		}
		if len(parts) == 2 && git.ValidObjectID(parts[1]) {
			generations = append(generations, kept{path: path, used: info.ModTime(), size: size})
		} else {
			leftovers = append(leftovers, kept{path: path, used: info.ModTime(), size: size})
		}
		return fs.SkipDir
	})
	if err != nil || keep.Limit <= 0 {
		return result, err
	}
	// The latest counts toward the limit and takes its place among the
	// most recently used, as a build's seeds are the latest and the recent
	// ones together, though it is kept whatever its place.
	if latest != "" {
		path := profile + "/" + generationsDirectory + "/" + latest
		if info, err := root.Lstat(path); err == nil && info.IsDir() {
			size, err := entrySize(root, path)
			if err != nil {
				return result, err
			}
			generations = append(generations, kept{path: path, used: info.ModTime(), size: size, latest: true})
		}
	}
	var total int64
	for _, item := range append(generations, leftovers...) {
		total += item.size
	}
	// What a build left that didn't finish goes first: under the
	// exclusive lock no build is running, as each holds the shared one.
	for _, leftover := range leftovers {
		if total <= keep.Limit {
			break
		}
		if err := remove(leftover.path, leftover.size); err != nil {
			return result, err
		}
		total -= leftover.size
	}
	sort.SliceStable(generations, func(i, j int) bool { return generations[i].used.After(generations[j].used) })
	for i := len(generations) - 1; i >= 0 && total > keep.Limit; i-- {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		generation := generations[i]
		if generation.latest {
			continue
		}
		if i < recentSeedLimit || generation.used.After(keep.Now.Add(-inUse)) {
			break
		}
		if err := remove(generation.path, generation.size); err != nil {
			return result, err
		}
		total -= generation.size
	}
	return result, nil
}

// entrySize is the space a cache entry's regular files take, links not
// followed, by their length, their apparent size, not the blocks the disk
// gives them: a PortIndex is written whole, so the two agree, and a sparse
// file, as a test makes, counts at its length.
func entrySize(root *os.Root, path string) (int64, error) {
	if info, err := root.Lstat(path); err != nil || !info.IsDir() {
		return 0, err
	}
	var size int64
	err := fs.WalkDir(root.FS(), path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		return nil
	})
	return size, err
}

func cacheHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// cacheContainer names directories whose children may be collectable entries.
func cacheContainer(parts []string) bool {
	return len(parts) == 1 && parts[0] == generationsDirectory
}

// cacheEntry names a disposable entry: a generation, or a leftover
// temporary build directory.
func cacheEntry(parts []string) bool {
	leftover := func(name string) bool { return strings.HasPrefix(name, ".") && name != "." && name != ".." }
	switch len(parts) {
	case 1:
		return leftover(parts[0])
	case 2:
		return parts[0] == generationsDirectory && (git.ValidObjectID(parts[1]) || leftover(parts[1]))
	}
	return false
}

func touchEntry(path string) error {
	now := time.Now()
	return os.Chtimes(path, now, now)
}
