package git_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/git"
	"github.com/stretchr/testify/require"
)

func TestChangedPathsIncludesBothSidesOfMovesAndRawNames(t *testing.T) {
	t.Parallel()
	repo := snapshotRepo(t)
	before := snapshotTree(t, repo,
		snapshotBlob(t, repo, "old\tname", "same bytes", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100644),
		snapshotBlob(t, repo, "unchanged", "keep", 0o100644),
	)
	after := snapshotTree(t, repo,
		snapshotBlob(t, repo, "new\nname", "same bytes", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100755),
		snapshotBlob(t, repo, "unchanged", "keep", 0o100644),
	)
	out, err := exec.CommandContext(t.Context(), "git", "-C", repo.Root, "config", "diff.renames", "true").CombinedOutput()
	require.NoError(t, err, "%s", out)
	paths, err := repo.ChangedPaths(t.Context(), before, after)
	require.NoError(t, err)
	require.Equal(t, []string{"mode", "new\nname", "old\tname"}, paths)
	sig := git.Signature{Name: "Fixture", Email: "fixture@example.invalid", When: time.Now()}
	commit, err := repo.WriteCommit(t.Context(), git.Commit{Tree: before, Message: "base", Author: sig, Committer: sig})
	require.NoError(t, err)
	fromCommit, err := repo.ChangedPaths(t.Context(), commit, after)
	require.NoError(t, err)
	require.Equal(t, paths, fromCommit)
	paths, err = repo.ChangedPaths(t.Context(), commit, before)
	require.NoError(t, err)
	require.Empty(t, paths)
	for _, invalid := range []string{"HEAD", "--help", "", strings.Repeat("f", 40)} {
		_, err := repo.ChangedPaths(t.Context(), invalid, after)
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = repo.ChangedPaths(ctx, before, after)
	require.ErrorIs(t, err, context.Canceled)
}

func TestChangedPathsNamesEveryKindOfChange(t *testing.T) {
	t.Parallel()
	repo := snapshotRepo(t)
	before := snapshotTree(t, repo,
		snapshotBlob(t, repo, "deleted", "removed bytes", 0o100644),
		snapshotBlob(t, repo, "old-name", "rename bytes", 0o100644),
		snapshotBlob(t, repo, "modified", "before", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100644),
		snapshotBlob(t, repo, "type", "plain file", 0o100644),
	)
	after := snapshotTree(t, repo,
		snapshotBlob(t, repo, "added\tname", "new bytes", 0o100644),
		snapshotBlob(t, repo, "new-name", "rename bytes", 0o100644),
		snapshotBlob(t, repo, "modified", "after", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100755),
		snapshotBlob(t, repo, "type", "modified", 0o120000),
	)
	paths, err := repo.ChangedPaths(t.Context(), before, after)
	require.NoError(t, err)
	require.Equal(t, []string{"added\tname", "deleted", "mode", "modified", "new-name", "old-name", "type"}, paths)
}

// ChangedPathsOf reads each pair's changes in one process, as
// ChangedPaths reads one: a pair that differs in nothing, and the same
// pair twice, among them (Then's item 6).
func TestChangedPathsOfReadsEachPairAsChangedPaths(t *testing.T) {
	t.Parallel()
	repo := snapshotRepo(t)
	before := snapshotTree(t, repo, snapshotBlob(t, repo, "a", "one", 0o100644), snapshotBlob(t, repo, "b", "keep", 0o100644))
	after := snapshotTree(t, repo, snapshotBlob(t, repo, "a", "two", 0o100644), snapshotBlob(t, repo, "b", "keep", 0o100644), snapshotBlob(t, repo, "new\nline", "x", 0o100644))
	pairs := [][2]string{{before, after}, {after, after}, {before, after}, {after, before}}
	changed, err := repo.ChangedPathsOf(t.Context(), pairs)
	require.NoError(t, err)
	require.Len(t, changed, len(pairs))
	for i, pair := range pairs {
		one, err := repo.ChangedPaths(t.Context(), pair[0], pair[1])
		require.NoError(t, err)
		require.Equal(t, one, changed[i], "pair %d", i)
	}
	none, err := repo.ChangedPathsOf(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, none)
}

// PathChanges names the same paths as ChangedPaths, each with what
// happened to it: added, removed, or, for an edit, a mode or a type
// change, modified; a move is a removal and an addition (#391).
func TestPathChangesSaysWhatHappenedToEachPath(t *testing.T) {
	t.Parallel()
	repo := snapshotRepo(t)
	before := snapshotTree(t, repo,
		snapshotBlob(t, repo, "deleted", "removed bytes", 0o100644),
		snapshotBlob(t, repo, "old-name", "rename bytes", 0o100644),
		snapshotBlob(t, repo, "modified", "before", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100644),
		snapshotBlob(t, repo, "type", "plain file", 0o100644),
	)
	after := snapshotTree(t, repo,
		snapshotBlob(t, repo, "added\tname", "new bytes", 0o100644),
		snapshotBlob(t, repo, "new-name", "rename bytes", 0o100644),
		snapshotBlob(t, repo, "modified", "after", 0o100644),
		snapshotBlob(t, repo, "mode", "script", 0o100755),
		snapshotBlob(t, repo, "type", "modified", 0o120000),
	)
	changes, err := repo.PathChanges(t.Context(), before, after)
	require.NoError(t, err)
	require.Equal(t, []git.PathChange{
		{Path: "added\tname", Change: git.Added},
		{Path: "deleted", Change: git.Removed},
		{Path: "mode", Change: git.Modified},
		{Path: "modified", Change: git.Modified},
		{Path: "new-name", Change: git.Added},
		{Path: "old-name", Change: git.Removed},
		{Path: "type", Change: git.Modified},
	}, changes)
	none, err := repo.PathChanges(t.Context(), before, before)
	require.NoError(t, err)
	require.Empty(t, none)
	_, err = repo.PathChanges(t.Context(), "HEAD", after)
	require.Error(t, err)
}
