package portindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/model"
)

// Source supplies the index of a tree: staged into the tree's root when it
// is not there yet, and opened from there after. Consumers that resolve
// names, discover dependents, select a survey's ports, or pack a source
// for verification ask a Source and never stage for themselves.
type Source interface {
	Index(context.Context, macports.Tree) (*Index, error)
}

// Stager is the Source that stages. It installs a tree's index into the
// tree's root once, Config resolving the indexer and Repo reading the
// sources, opens it from there after, and remembers what it staged, so a
// command that resolves names repeatedly against one tree indexes it once.
// A tree that names no platform is indexed for the native one.
//
// WithoutBase builds a tree's index from the nearest cached generation
// rather than from the tree's recorded base. Name lookup prefers that, as
// it needs no generation of master to resolve a name; verification keeps
// the base, so a candidate's index derives from it, and a snapshot, which
// has no commit, is bracketed against the mirror's index by its base's.
type Stager struct {
	Repo   *git.Repository
	Config Config
	// NativePlatform supplies the platform for a tree that names none; nil
	// refuses such a tree.
	NativePlatform func(context.Context) (model.Platform, error)
	WithoutBase    bool

	mu     sync.Mutex
	staged map[string]staged
}

// Index stages the tree's index for its platform on first sight, and opens
// the generation it staged, which is that platform's whoever installs
// another into the same root: Tart stages two releases of one revision at
// once, in one workspace, and the second was handed the first's index.
func (s *Stager) Index(ctx context.Context, tree macports.Tree) (*Index, error) {
	if s == nil || s.Repo == nil {
		return nil, fmt.Errorf("portindex: a repository is required to stage an index")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A workspace projects a tree the repository already validated, and
	// may hold nothing yet; a plain materialization is checked.
	if !tree.Projected() {
		if err := macports.ValidatePortsTree(tree.Root(), s.Repo.Root); err != nil {
			return nil, err
		}
	}
	platform := tree.Platform()
	if platform.OS == "" {
		if s.NativePlatform == nil {
			return nil, fmt.Errorf("portindex: the tree names no platform to index for")
		}
		var err error
		if platform, err = s.NativePlatform(ctx); err != nil {
			return nil, err
		}
	}
	key := strings.Join([]string{tree.Root(), string(tree.Source().Tree), platform.OS, platform.Version, platform.Architecture}, "\x00")
	if earlier, ok := s.staged[key]; ok {
		index, err := reopen(ctx, earlier)
		if index != nil || err != nil {
			return index, err
		}
		// The cache has since let the generation go; it's staged again.
	}
	source := tree.Source()
	if s.WithoutBase {
		// A base that is a commit of this very tree, as an update planned
		// from master has, is the tree's commit, which the mirror bootstrap
		// brackets; dropped with the base, it cost CI a full pass.
		if source.Commit == "" && source.Base != "" {
			if baseTree, err := sourceBaseTree(ctx, s.Repo, source); err == nil && baseTree == string(source.Tree) && baseTree != string(source.Base) {
				source.Commit = source.Base
			}
		}
		source.Base = ""
	}
	entry, err := Stage(ctx, s.Repo, source, platform, s.Config, tree)
	if err != nil {
		return nil, err
	}
	if s.staged == nil {
		s.staged = map[string]staged{}
	}
	meta, _ := readGeneration(entry)
	s.staged[key] = staged{entry: entry, strict: meta.Strict}
	return Open(entry)
}

// staged is a generation a stager staged, and whether it was strict, as a
// candidate's is.
type staged struct {
	entry  string
	strict bool
}

// reopen opens a generation this stager staged earlier, under its
// environment's shared lock, and marks it used, so a long-lived process,
// serve's, that comes back to a tree hours later keeps the generation from
// the cache's size limit while it reads, or learns it is gone. A nil index
// and no error means it is gone, or a cleanup holds its environment now, or
// what is there now is not what was staged: a generation of the same tree
// that another stager built without every port, where this one's was strict.
func reopen(ctx context.Context, earlier staged) (*Index, error) {
	entry := earlier.entry
	profile := filepath.Dir(filepath.Dir(entry))
	guard, err := filelock.TryExisting(ctx, filepath.Join(profile, cacheLockName), filelock.Shared)
	if errors.Is(err, filelock.ErrBusy) || errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	if !validIndexEntry(entry) {
		return nil, nil
	}
	meta, ok := readGeneration(entry)
	if !ok || meta.Tree != filepath.Base(entry) || earlier.strict && !meta.Strict {
		return nil, nil
	}
	if err := touchEntry(entry); err != nil {
		return nil, err
	}
	return Open(entry)
}
