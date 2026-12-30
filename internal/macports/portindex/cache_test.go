package portindex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/filelock"
	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/workspace"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/progress"
	"github.com/herbygillot/dockhand/internal/testsupport"
	"github.com/stretchr/testify/require"
)

type indexFixture struct {
	t      *testing.T
	root   string
	repo   *git.Repository
	config Config
}

func newIndexFixture(t *testing.T) *indexFixture {
	t.Helper()
	executable := testsupport.MacPortsTool(t, "portindex")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	f := &indexFixture{t: t, root: t.TempDir(), config: Config{Env: os.Environ(), Executable: executable, CacheDirectory: t.TempDir()}}
	f.run("init", "-q", "-b", "main")
	var err error
	f.repo, err = git.Open(t.Context(), f.root, git.Program{Env: os.Environ()})
	require.NoError(t, err)
	return f
}

func (f *indexFixture) run(args ...string) string {
	f.t.Helper()
	command := exec.CommandContext(f.t.Context(), "git", args...)
	command.Dir = f.root
	out, err := command.CombinedOutput()
	require.NoError(f.t, err, "%s", out)
	return strings.TrimSpace(string(out))
}

func (f *indexFixture) put(name, text string) {
	f.t.Helper()
	file := filepath.Join(f.root, filepath.FromSlash(name))
	require.NoError(f.t, os.MkdirAll(filepath.Dir(file), 0700))
	require.NoError(f.t, os.WriteFile(file, []byte(text), 0600))
}

func (f *indexFixture) remove(name string) {
	require.NoError(f.t, os.RemoveAll(filepath.Join(f.root, filepath.FromSlash(name))))
}

// commit records the working files and returns the commit and its tree.
func (f *indexFixture) commit() (commit, tree string) {
	f.t.Helper()
	f.run("add", "-A", ".")
	f.run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "fixture")
	return f.run("rev-parse", "HEAD"), f.run("rev-parse", "HEAD^{tree}")
}

// stage materializes the source tree privately and stages its index there,
// returning the opened index and the progress messages.
func (f *indexFixture) stage(source model.Source) (*Index, []string, error) {
	f.t.Helper()
	snapshot, err := f.repo.Materialize(f.t.Context(), string(source.Tree))
	require.NoError(f.t, err)
	f.t.Cleanup(func() { snapshot.Close() })
	var mu sync.Mutex
	var messages []string
	ctx := progress.WithReporter(f.t.Context(), func(update progress.Update) {
		mu.Lock()
		defer mu.Unlock()
		messages = append(messages, update.Message)
	})
	into, err := macports.NewTree(source, snapshot.Root, testPlatform)
	if err != nil {
		return nil, nil, err
	}
	if _, err := Stage(ctx, f.repo, source, testPlatform, f.config, into); err != nil {
		return nil, messages, err
	}
	index, err := Open(snapshot.Root)
	require.NoError(f.t, err)
	return index, messages, nil
}

func (f *indexFixture) environment() string {
	f.t.Helper()
	entries, err := os.ReadDir(f.config.CacheDirectory)
	require.NoError(f.t, err)
	require.Len(f.t, entries, 1)
	return filepath.Join(f.config.CacheDirectory, entries[0].Name())
}

func (f *indexFixture) latest() string {
	data, err := os.ReadFile(filepath.Join(f.environment(), latestFileName))
	require.NoError(f.t, err)
	return strings.TrimSpace(string(data))
}

func requireVersion(t *testing.T, index *Index, name, version string) {
	t.Helper()
	entry, err := index.Lookup(name)
	require.NoError(t, err)
	require.Equal(t, version, entry.Fields["version"])
}

const workingPortfile = "PortSystem 1.0\nname working\nversion 1\ncategories devel\n"

func TestStageSharesOneGenerationAcrossConsumers(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	_, tree := f.commit()
	source := model.Source{Tree: model.ObjectID(tree)}
	index, messages, err := f.stage(source)
	require.NoError(t, err)
	requireVersion(t, index, "working", "1")
	require.Contains(t, strings.Join(messages, "\n"), "Generating full PortIndex for tree "+tree[:12])
	require.Contains(t, strings.Join(messages, "\n"), "full pass")

	index, messages, err = f.stage(source)
	require.NoError(t, err)
	requireVersion(t, index, "working", "1")
	joined := strings.Join(messages, "\n")
	require.Contains(t, joined, "Using the cached PortIndex for tree "+tree[:12])
	require.NotContains(t, joined, "Generating")
	require.NotContains(t, joined, "Updating")
	meta, ok := readGeneration(filepath.Join(f.environment(), generationsDirectory, tree))
	require.True(t, ok)
	require.Equal(t, tree, meta.Tree)
	require.True(t, meta.Full)
	require.False(t, meta.Strict)
	require.Equal(t, tree, f.latest())
	data, err := os.ReadFile(filepath.Join(f.environment(), environmentFileName))
	require.NoError(t, err)
	require.Contains(t, string(data), f.config.Executable)
}

func TestCandidateDerivesFromBaseAndLaterMasterAdvancesIncrementally(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	f.put("devel/other/Portfile", "PortSystem 1.0\nname other\nversion 1\ncategories devel\n")
	base, baseTree := f.commit()
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	candidate, candidateTree := f.commit()
	source := model.Source{Commit: model.ObjectID(candidate), Tree: model.ObjectID(candidateTree), Base: model.ObjectID(base)}

	index, messages, err := f.stage(source)
	require.NoError(t, err)
	requireVersion(t, index, "working", "2")
	joined := strings.Join(messages, "\n")
	require.Contains(t, joined, "Generating full PortIndex for base "+base[:12]+"'s tree "+baseTree[:12])
	require.Contains(t, joined, "Updating PortIndex for the revision's tree "+candidateTree[:12]+" from 1 changed path")
	require.Equal(t, 1, strings.Count(joined, "Generating full"))
	baseMeta, ok := readGeneration(filepath.Join(f.environment(), generationsDirectory, baseTree))
	require.True(t, ok)
	require.False(t, baseMeta.Strict)
	candidateMeta, ok := readGeneration(filepath.Join(f.environment(), generationsDirectory, candidateTree))
	require.True(t, ok)
	require.True(t, candidateMeta.Strict)
	require.Equal(t, baseTree, candidateMeta.Seed)
	require.Equal(t, baseTree, f.latest(), "candidate generations must not displace the upstream seed")

	// A later consumer of the same candidate, such as verification staging
	// after discovery, reuses the completed generation.
	_, messages, err = f.stage(source)
	require.NoError(t, err)
	joined = strings.Join(messages, "\n")
	require.Contains(t, joined, "Using the cached PortIndex for the revision's tree "+candidateTree[:12])
	require.NotContains(t, joined, "Generating")
	require.NotContains(t, joined, "Updating")

	// Upstream moves on; the new master derives from the retained seed.
	f.run("checkout", "-q", base)
	f.put("devel/other/Portfile", "PortSystem 1.0\nname other\nversion 3\ncategories devel\n")
	_, masterTree := f.commit()
	index, messages, err = f.stage(model.Source{Tree: model.ObjectID(masterTree)})
	require.NoError(t, err)
	requireVersion(t, index, "other", "3")
	requireVersion(t, index, "working", "1")
	joined = strings.Join(messages, "\n")
	require.Contains(t, joined, "Updating PortIndex for tree "+masterTree[:12]+" from 1 changed path")
	require.NotContains(t, joined, "Generating full")
	require.Equal(t, masterTree, f.latest())
}

func TestStrictRequestsDoNotReusePartialGenerations(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	f.put("devel/broken/Portfile", "PortSystem 1.0\nerror {existing failure}\n")
	base, _ := f.commit()
	f.put("devel/broken/Portfile", "PortSystem 1.0\nerror {changed failure}\n")
	commit, tree := f.commit()
	source := model.Source{Commit: model.ObjectID(commit), Tree: model.ObjectID(tree)}
	index, _, err := f.stage(source)
	require.NoError(t, err)
	_, err = index.Lookup("working")
	require.NoError(t, err)
	_, err = index.Lookup("broken")
	require.ErrorIs(t, err, ErrNotIndexed)

	source.Base = model.ObjectID(base)
	_, _, err = f.stage(source)
	require.Error(t, err, "a partial index must not hide a changed-port failure from a contribution")
	meta, ok := readGeneration(filepath.Join(f.environment(), generationsDirectory, tree))
	require.True(t, ok, "the partial generation survives the failed strict attempt")
	require.False(t, meta.Strict)
}

func TestStageReusesTreeDiffsAndInvalidatesSharedResources(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile+"subport child {}\n")
	f.put("devel/removed/Portfile", "PortSystem 1.0\nname removed\nversion 1\ncategories devel\n")
	f.put("devel/broken/Portfile", "PortSystem 1.0\nerror broken\n")
	stage := func(wantFull bool, check func(*Index)) {
		t.Helper()
		_, tree := f.commit()
		index, messages, err := f.stage(model.Source{Tree: model.ObjectID(tree)})
		require.NoError(t, err)
		joined := strings.Join(messages, "\n")
		if wantFull {
			require.Contains(t, joined, "Generating full PortIndex")
		} else {
			require.Contains(t, joined, "Updating PortIndex for tree")
			require.NotContains(t, joined, "Generating full PortIndex")
		}
		check(index)
	}
	stage(true, func(index *Index) { _, err := index.Lookup("child"); require.NoError(t, err) })
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	f.remove("devel/removed")
	stage(false, func(index *Index) {
		requireVersion(t, index, "working", "2")
		for _, name := range []string{"child", "removed", "broken"} {
			_, err := index.Lookup(name)
			require.ErrorIs(t, err, ErrNotIndexed)
		}
	})
	f.put("_resources/port1.0/group/fixture-1.0.tcl", "set fixture 1\n")
	stage(true, func(index *Index) { requireVersion(t, index, "working", "2") })
}

func TestConcurrentStagersShareOneBuild(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	_, tree := f.commit()
	source := model.Source{Tree: model.ObjectID(tree)}
	var mu sync.Mutex
	var messages []string
	ctx := progress.WithReporter(context.Background(), func(update progress.Update) {
		mu.Lock()
		defer mu.Unlock()
		messages = append(messages, update.Message)
	})
	var group sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		snapshot, err := f.repo.Materialize(t.Context(), tree)
		require.NoError(t, err)
		t.Cleanup(func() { snapshot.Close() })
		group.Add(1)
		go func(i int, root string) {
			defer group.Done()
			into, err := macports.NewTree(source, root, testPlatform)
			if err != nil {
				errs[i] = err
				return
			}
			_, errs[i] = Stage(ctx, f.repo, source, testPlatform, f.config, into)
		}(i, snapshot.Root)
	}
	group.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	joined := strings.Join(messages, "\n")
	require.Equal(t, 1, strings.Count(joined, "Generating full PortIndex"), joined)
}

// commitAt records the working files with the given author and committer
// time, so a test can bracket commits against a mirror's Last-Modified.
func (f *indexFixture) commitAt(when time.Time) (commit, tree string) {
	f.t.Helper()
	f.run("add", "-A", ".")
	command := exec.CommandContext(f.t.Context(), "git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "fixture")
	command.Dir = f.root
	stamp := when.UTC().Format(time.RFC3339)
	command.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
	out, err := command.CombinedOutput()
	require.NoError(f.t, err, "%s", out)
	return f.run("rev-parse", "HEAD"), f.run("rev-parse", "HEAD^{tree}")
}

// A cold cache with the mirror enabled seeds from the mirror's index instead
// of a full pass: the index's Last-Modified less the margin brackets a master
// commit, the paths changed from it to the target are re-indexed, and the
// generation records the provenance and is never strict. A target older than
// the mirror's index, a shared-resource change since the bracket, and a cache
// without the mirror each index in full; a strict candidate still derives
// from the mirror-seeded base through the ordinary incremental path.
func TestMirrorBootstrapSeedsAColdCacheWithinItsBracket(t *testing.T) {
	f := newIndexFixture(t)
	start := time.Date(2026, 9, 21, 8, 0, 0, 0, time.UTC)
	f.put("devel/working/Portfile", workingPortfile)
	f.put("devel/other/Portfile", "PortSystem 1.0\nname other\nversion 1\ncategories devel\n")
	older, olderTree := f.commitAt(start)
	_, _, err := f.stage(model.Source{Commit: model.ObjectID(older), Tree: model.ObjectID(olderTree)})
	require.NoError(t, err)
	mirrored, err := os.ReadFile(filepath.Join(f.environment(), generationsDirectory, olderTree, portIndexName))
	require.NoError(t, err)
	lastModified := start.Add(150 * time.Minute)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		require.Equal(t, "/PortIndex", r.URL.Path)
		w.Header().Set("Last-Modified", lastModified.Format(http.TimeFormat))
		w.Write(mirrored)
	}))
	defer server.Close()
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	f.put("devel/new/Portfile", "PortSystem 1.0\nname new\nversion 1\ncategories devel\n")
	newer, newerTree := f.commitAt(start.Add(3 * time.Hour))

	cold := *f
	cold.config.CacheDirectory = t.TempDir()
	cold.config.Mirror = &Mirror{HTTP: server.Client(), URL: server.URL + "/PortIndex"}
	index, messages, err := cold.stage(model.Source{Commit: model.ObjectID(newer), Tree: model.ObjectID(newerTree)})
	require.NoError(t, err)
	requireVersion(t, index, "working", "2")
	requireVersion(t, index, "new", "1")
	requireVersion(t, index, "other", "1")
	joined := strings.Join(messages, "\n")
	require.Contains(t, joined, "Seeding the PortIndex from the mirror index of 2026-09-21T10:30:00Z, re-indexing 2 paths changed since master "+older[:12])
	require.Contains(t, joined, "incremental from the mirror")
	require.NotContains(t, joined, "Generating full PortIndex")
	require.Equal(t, 1, requests)
	meta, ok := readGeneration(filepath.Join(cold.environment(), generationsDirectory, newerTree))
	require.True(t, ok)
	require.False(t, meta.Full)
	require.False(t, meta.Strict, "the mirror's indexer is not the local one")
	require.Empty(t, meta.Seed)
	require.Equal(t, 2, meta.Changed)
	require.Positive(t, meta.Duration)
	require.NotNil(t, meta.Mirror)
	require.Equal(t, &mirrorProvenance{URL: server.URL + "/PortIndex", LastModified: lastModified, Commit: older, Margin: "2h0m0s"}, meta.Mirror)
	entries, err := os.ReadDir(cold.environment())
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".mirror-seed-"), "the downloaded seed is removed")
	}

	// A strict candidate derives from the mirror-seeded base as from any other.
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 3", 1))
	f.run("add", "-A", ".")
	candidateTree := f.run("write-tree")
	require.NotEqual(t, newerTree, candidateTree)
	index, _, err = cold.stage(model.Source{Tree: model.ObjectID(candidateTree), Base: model.ObjectID(newer)})
	require.NoError(t, err)
	requireVersion(t, index, "working", "3")
	meta, ok = readGeneration(filepath.Join(cold.environment(), generationsDirectory, candidateTree))
	require.True(t, ok)
	require.True(t, meta.Strict)
	require.Equal(t, newerTree, meta.Seed)
	require.Nil(t, meta.Mirror)
	require.Equal(t, 1, requests, "the base generation was reused")
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))

	// A target older than the mirror's index cannot be made current from it.
	stale := *f
	stale.config.CacheDirectory = t.TempDir()
	stale.config.Mirror = cold.config.Mirror
	_, messages, err = stale.stage(model.Source{Commit: model.ObjectID(older), Tree: model.ObjectID(olderTree)})
	require.NoError(t, err)
	require.Contains(t, strings.Join(messages, "\n"), "predates the mirror index")
	require.Contains(t, strings.Join(messages, "\n"), "Generating full PortIndex")
	require.Equal(t, 2, requests)

	// Shared resources changed since the bracket need a full pass.
	f.put("_resources/port1.0/group/fixture-1.0.tcl", "# a group\n")
	grouped, groupedTree := f.commitAt(start.Add(4 * time.Hour))
	resourced := *f
	resourced.config.CacheDirectory = t.TempDir()
	resourced.config.Mirror = cold.config.Mirror
	_, messages, err = resourced.stage(model.Source{Commit: model.ObjectID(grouped), Tree: model.ObjectID(groupedTree)})
	require.NoError(t, err)
	require.Contains(t, strings.Join(messages, "\n"), "Shared resources changed since the mirror index's bracket "+older[:12])
	require.Contains(t, strings.Join(messages, "\n"), "Generating full PortIndex")
	require.Equal(t, 3, requests)

	// Without the mirror a cold cache builds locally and touches no network.
	offline := *f
	offline.config.CacheDirectory = t.TempDir()
	offline.config.Mirror = nil
	_, messages, err = offline.stage(model.Source{Commit: model.ObjectID(newer), Tree: model.ObjectID(newerTree)})
	require.NoError(t, err)
	require.Contains(t, strings.Join(messages, "\n"), "Generating full PortIndex")
	require.Equal(t, 3, requests)
	meta, ok = readGeneration(filepath.Join(offline.environment(), generationsDirectory, newerTree))
	require.True(t, ok)
	require.True(t, meta.Full)
	require.Positive(t, meta.Duration)

	// A mirror that cannot be reached is a seed that was not there: the
	// index is built in full and the command goes on.
	unreachable := *f
	unreachable.config.CacheDirectory = t.TempDir()
	unreachable.config.Mirror = &Mirror{HTTP: server.Client(), URL: "http://127.0.0.1:1/PortIndex"}
	_, messages, err = unreachable.stage(model.Source{Commit: model.ObjectID(newer), Tree: model.ObjectID(newerTree)})
	require.NoError(t, err)
	require.Contains(t, strings.Join(messages, "\n"), "Mirror index unavailable, indexing in full")
	require.Contains(t, strings.Join(messages, "\n"), "Generating full PortIndex")
	meta, ok = readGeneration(filepath.Join(unreachable.environment(), generationsDirectory, newerTree))
	require.True(t, ok)
	require.True(t, meta.Full)
	require.Nil(t, meta.Mirror)

	// A source that names its commit only as its base, as an update planned
	// from master has, is seeded as well, by Stage and by a Stager that
	// drops bases; it was indexed in full, about 16 minutes in CI on Intel
	// (2026-10-06).
	based := model.Source{Tree: model.ObjectID(newerTree), Base: model.ObjectID(newer)}
	byBase := *f
	byBase.config.CacheDirectory = t.TempDir()
	byBase.config.Mirror = cold.config.Mirror
	_, messages, err = byBase.stage(based)
	require.NoError(t, err)
	require.Contains(t, strings.Join(messages, "\n"), "Seeding the PortIndex from the mirror index")

	var stagerMessages []string
	ctx := progress.WithReporter(t.Context(), func(update progress.Update) { stagerMessages = append(stagerMessages, update.Message) })
	snapshot, err := f.repo.Materialize(t.Context(), newerTree)
	require.NoError(t, err)
	defer snapshot.Close()
	into, err := macports.NewTree(based, snapshot.Root, testPlatform)
	require.NoError(t, err)
	config := f.config
	config.CacheDirectory = t.TempDir()
	config.Mirror = cold.config.Mirror
	_, err = (&Stager{Repo: f.repo, Config: config, WithoutBase: true}).Index(ctx, into)
	require.NoError(t, err)
	require.Contains(t, strings.Join(stagerMessages, "\n"), "Seeding the PortIndex from the mirror index")
}

// Index generation lists what the root holds, so a sparse workspace handed
// in as the root is widened to the whole tree before the indexer runs, and
// the index it produces holds every port.
func TestIndexGenerationWidensASparseWorkspace(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	f.put("devel/other/Portfile", "PortSystem 1.0\nname other\nversion 1\ncategories devel\n")
	commit, tree := f.commit()
	source := model.Source{Commit: model.ObjectID(commit), Tree: model.ObjectID(tree)}
	ws, err := workspace.Open(workspace.MacPorts(t.Context()), f.repo, source)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.EnsurePort(t.Context(), model.Target{Name: "working", Portfile: "devel/working/Portfile"}))
	require.False(t, ws.Scope().All)
	into, err := ws.Tree(testPlatform)
	require.NoError(t, err)
	_, err = Stage(t.Context(), f.repo, source, testPlatform, f.config, into)
	require.NoError(t, err)
	require.True(t, ws.Scope().All, "generation widened the workspace")
	index, err := Open(ws.Root())
	require.NoError(t, err)
	requireVersion(t, index, "other", "1")
	requireVersion(t, index, "working", "1")
}

// The indexer is told the platform's variables, and on a host that isn't a
// Mac, the Mac's developer tools as MacPorts' builders are set up, with
// Xcode (D2): a Mac answers for its own. A cache is kept for what its
// indexer is told, so an index built under another description isn't
// reused.
func TestTheIndexerIsToldTheBuildersTools(t *testing.T) {
	platform := model.Platform{OS: "darwin", Version: "21", Architecture: "arm64"}
	plain, err := macports.PlatformVariables(platform)
	require.NoError(t, err)
	onMac, err := told("darwin", platform)
	require.NoError(t, err)
	require.Equal(t, plain, onMac, "a Mac answers for its own tools")
	modelled, err := macports.ModelVariables(platform, "")
	require.NoError(t, err)
	elsewhere, err := told("linux", platform)
	require.NoError(t, err)
	require.Equal(t, modelled, elsewhere)
	require.Contains(t, elsewhere, "developer_dir "+macports.XcodeDeveloper, "the builders' tools, with Xcode")
}

// A stager staging one tree for two releases in one root, as Tart stages
// two releases of a revision at once, opens each release's own generation:
// keyed by root and tree alone, the second was handed the first's (batch
// 14).
func TestAStagerGivesEachReleaseItsOwnIndex(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	commit, tree := f.commit()
	source := model.Source{Commit: model.ObjectID(commit), Tree: model.ObjectID(tree)}
	snapshot, err := f.repo.Materialize(t.Context(), tree)
	require.NoError(t, err)
	t.Cleanup(func() { snapshot.Close() })
	stager := &Stager{Repo: f.repo, Config: f.config}
	files := map[string][]string{}
	for _, platform := range []model.Platform{testPlatform, {OS: "darwin", Version: "21", Architecture: "arm64"}} {
		into, err := macports.NewTree(source, snapshot.Root, platform)
		require.NoError(t, err)
		index, err := stager.Index(t.Context(), into)
		require.NoError(t, err)
		requireVersion(t, index, "working", "1")
		files[platform.Version] = index.Files()
	}
	require.NotEqual(t, files["25"], files["21"])
	for _, release := range files {
		require.True(t, strings.HasPrefix(release[0], f.config.CacheDirectory), "opened where it was staged: %s", release[0])
	}
}

// A tree that is its own base, as a baseline check's is, is indexed as
// upstream's, past a port of its own that doesn't parse; and so is a
// candidate whose change reaches _resources, whose full pass a strict
// request would fail on the base's broken port, which isn't the
// candidate's (batch 14).
func TestABaselineAndAResourcesChangeIndexPastTheBasesBrokenPorts(t *testing.T) {
	f := newIndexFixture(t)
	f.put("_resources/port1.0/group/fixture-1.0.tcl", "# fixture\n")
	f.put("devel/working/Portfile", workingPortfile)
	f.put("devel/broken/Portfile", "PortSystem 1.0\nerror {existing failure}\n")
	base, baseTree := f.commit()
	index, _, err := f.stage(model.Source{Commit: model.ObjectID(base), Tree: model.ObjectID(baseTree), Base: model.ObjectID(base)})
	require.NoError(t, err)
	requireVersion(t, index, "working", "1")

	f.put("_resources/port1.0/group/fixture-1.0.tcl", "# fixture, changed\n")
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	candidate, candidateTree := f.commit()
	index, _, err = f.stage(model.Source{Commit: model.ObjectID(candidate), Tree: model.ObjectID(candidateTree), Base: model.ObjectID(base)})
	require.NoError(t, err)
	requireVersion(t, index, "working", "2")
	meta, ok := readGeneration(filepath.Join(f.environment(), generationsDirectory, candidateTree))
	require.True(t, ok)
	require.False(t, meta.Strict)
	require.Equal(t, baseTree, f.latest(), "the candidate still doesn't displace the upstream seed")
}

// A wait for the cache, which a cleanup of old indexes holds exclusively,
// is said once it has gone on a while (field testing at c9ad2112, where a
// look waited unsaid).
func TestAWaitForTheCacheIsSaid(t *testing.T) {
	config := Config{Env: os.Environ(), Executable: "/bin/true", Digest: "sha256:" + strings.Repeat("0", 64), CacheDirectory: t.TempDir()}
	platform := model.Platform{OS: "darwin", Version: "25", Architecture: "arm64"}
	opened, err := openCache(t.Context(), config, platform)
	require.NoError(t, err)
	directory := opened.directory
	require.NoError(t, opened.Close())
	held, err := filelock.Acquire(t.Context(), filepath.Join(directory, cacheLockName), filelock.Exclusive)
	require.NoError(t, err)
	saidAfter := waitSaidAfter
	waitSaidAfter = 10 * time.Millisecond
	t.Cleanup(func() { waitSaidAfter = saidAfter })
	var mu sync.Mutex
	var said []string
	ctx := progress.WithReporter(t.Context(), func(update progress.Update) {
		mu.Lock()
		defer mu.Unlock()
		said = append(said, update.Message)
	})
	done := make(chan error, 1)
	go func() {
		c, err := openCache(ctx, config, platform)
		if err == nil {
			err = c.Close()
		}
		done <- err
	}()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(said) == 1
	}, testsupport.Settle, 5*time.Millisecond)
	require.NoError(t, held.Close())
	require.NoError(t, <-done)
	require.Equal(t, []string{"Waiting for the PortIndex cache, which another dockhand is clearing of old indexes"}, said)
}

// A build holds its environment to the size limit once it is done: the
// generations past it that no build seeds from go, and the one just built,
// the latest, and the recent ones stay (#415).
func TestABuildHoldsItsEnvironmentToTheSizeLimit(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	_, first := f.commit()
	_, _, err := f.stage(model.Source{Tree: model.ObjectID(first)})
	require.NoError(t, err)
	old := time.Now().Add(-3 * time.Hour)
	var stale []string
	for i := range recentSeedLimit + 2 {
		path := filepath.Join(f.environment(), generationsDirectory, fmt.Sprintf("%040x", i+1))
		require.NoError(t, os.MkdirAll(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(path, portIndexName), []byte("x"), 0600))
		at := old.Add(-time.Duration(i) * time.Minute)
		require.NoError(t, os.Chtimes(path, at, at))
		stale = append(stale, path)
	}
	defer func(limit int64) { sizeLimit = limit }(sizeLimit)
	sizeLimit = 1

	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	_, second := f.commit()
	index, _, err := f.stage(model.Source{Tree: model.ObjectID(second)})
	require.NoError(t, err)
	requireVersion(t, index, "working", "2")
	generations := filepath.Join(f.environment(), generationsDirectory)
	require.DirExists(t, filepath.Join(generations, second))
	require.DirExists(t, filepath.Join(generations, first))
	// The new one, the latest, the first, and 6 of the stale ones are the
	// 8 most recently used.
	for _, path := range stale[:recentSeedLimit-2] {
		require.DirExists(t, path)
	}
	for _, path := range stale[recentSeedLimit-2:] {
		require.NoDirExists(t, path)
	}

	// Reusing a generation builds nothing, and prunes nothing.
	extra := filepath.Join(generations, fmt.Sprintf("%040x", 99))
	require.NoError(t, os.MkdirAll(extra, 0700))
	require.NoError(t, os.Chtimes(extra, old.Add(-time.Hour), old.Add(-time.Hour)))
	_, _, err = f.stage(model.Source{Tree: model.ObjectID(second)})
	require.NoError(t, err)
	require.DirExists(t, extra)
}

// A stager that comes back to a tree it staged marks its generation used,
// and stages it again where the cache has let it go meanwhile, as serve
// does hours later (#415).
func TestAStagerComingBackToATreeKeepsOrRestagesItsGeneration(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	commit, tree := f.commit()
	source := model.Source{Commit: model.ObjectID(commit), Tree: model.ObjectID(tree)}
	snapshot, err := f.repo.Materialize(t.Context(), tree)
	require.NoError(t, err)
	t.Cleanup(func() { snapshot.Close() })
	into, err := macports.NewTree(source, snapshot.Root, testPlatform)
	require.NoError(t, err)
	stager := &Stager{Repo: f.repo, Config: f.config}
	_, err = stager.Index(t.Context(), into)
	require.NoError(t, err)
	generation := filepath.Join(f.environment(), generationsDirectory, tree)
	old := time.Now().Add(-5 * time.Hour)
	require.NoError(t, os.Chtimes(generation, old, old))

	index, err := stager.Index(t.Context(), into)
	require.NoError(t, err)
	requireVersion(t, index, "working", "1")
	info, err := os.Stat(generation)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), info.ModTime(), time.Minute)

	require.NoError(t, os.RemoveAll(generation))
	index, err = stager.Index(t.Context(), into)
	require.NoError(t, err)
	requireVersion(t, index, "working", "1")
	require.DirExists(t, generation)
}

// A stager that staged a candidate strictly doesn't take, coming back to
// it, a generation of the same tree another stager built since without
// every port: it stages the strict one again (#415).
func TestAStagerComingBackToAStrictTreeTakesNoPartialOne(t *testing.T) {
	f := newIndexFixture(t)
	f.put("devel/working/Portfile", workingPortfile)
	base, _ := f.commit()
	f.put("devel/working/Portfile", strings.Replace(workingPortfile, "version 1", "version 2", 1))
	commit, tree := f.commit()
	source := model.Source{Commit: model.ObjectID(commit), Tree: model.ObjectID(tree), Base: model.ObjectID(base)}
	snapshot, err := f.repo.Materialize(t.Context(), tree)
	require.NoError(t, err)
	t.Cleanup(func() { snapshot.Close() })
	into, err := macports.NewTree(source, snapshot.Root, testPlatform)
	require.NoError(t, err)
	stager := &Stager{Repo: f.repo, Config: f.config}
	_, err = stager.Index(t.Context(), into)
	require.NoError(t, err)
	generation := filepath.Join(f.environment(), generationsDirectory, tree)
	meta, ok := readGeneration(generation)
	require.True(t, ok)
	require.True(t, meta.Strict)

	meta.Strict = false
	encoded, err := json.Marshal(meta)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(generation, generationFileName), encoded, 0600))
	index, err := stager.Index(t.Context(), into)
	require.NoError(t, err)
	requireVersion(t, index, "working", "2")
	meta, ok = readGeneration(generation)
	require.True(t, ok)
	require.True(t, meta.Strict, "staged strictly again")
}
