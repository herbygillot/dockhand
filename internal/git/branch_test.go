package git_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/testsupport"
	"github.com/stretchr/testify/require"
)

func TestBranchLockChild(t *testing.T) {
	path := os.Getenv("DOCKHAND_BRANCH_LOCK_CHILD")
	if path == "" {
		t.Skip("subprocess helper")
	}
	repo, err := git.Open(t.Context(), path, git.Program{Env: testsupport.GitEnv(t)})
	require.NoError(t, err)
	require.NoError(t, repo.WithBranchLock(t.Context(), "candidate", func(ctx context.Context) error {
		fmt.Fprintln(os.Stdout, "locked")
		if executable := os.Getenv("DOCKHAND_BRANCH_LOCK_GIT"); executable != "" {
			repo.Executable = executable
			_, err := repo.ReadRef(ctx, "refs/heads/candidate")
			return err
		}
		_, err := bufio.NewReader(os.Stdin).ReadString('\n')
		return err
	}))
}

func TestBranchLockCoordinatesProcessesAndReleasesOnExit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testsupport.Git(t, root, "init", "--quiet")
	repo, err := git.Open(t.Context(), root, git.Program{Env: testsupport.GitEnv(t)})
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBranchLockChild$")
	child.Env = append(os.Environ(), "DOCKHAND_BRANCH_LOCK_CHILD="+root)
	input, err := child.StdinPipe()
	require.NoError(t, err)
	defer input.Close()
	out, err := child.StdoutPipe()
	require.NoError(t, err)
	child.Stderr = os.Stderr
	require.NoError(t, child.Start())
	defer child.Process.Kill()
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(out).ReadString('\n'); ready <- line }()
	select {
	case line := <-ready:
		require.Equal(t, "locked\n", line)
	case <-time.After(10 * time.Second):
		t.Fatal("child failed to acquire lock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, repo.WithBranchLock(ctx, "candidate", func(context.Context) error { t.Error("overlapping critical sections"); return nil }), context.DeadlineExceeded)
	require.NoError(t, repo.WithBranchLock(t.Context(), "independent", func(context.Context) error { return nil }))
	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	require.NoError(t, repo.WithBranchLock(ctx2, "candidate", func(context.Context) error { return nil }))
	require.NoError(t, repo.WithBranchLock(ctx2, "candidate", func(context.Context) error { return nil }), "existing lockfiles are reusable")
	require.Error(t, repo.WithBranchLock(t.Context(), "bad..branch", func(context.Context) error { t.Error("invalid branch"); return nil }))
}

func TestAuthorUsesRepositoryIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testsupport.Git(t, root, "init", "--quiet")
	testsupport.Git(t, root, "config", "user.name", "Fixture Author")
	testsupport.Git(t, root, "config", "user.email", "fixture@example.invalid")
	// Repository operations ignore ambient Git author overrides, and the
	// global configuration's identity gives way to the repository's.
	repo, err := git.Open(t.Context(), root, git.Program{Env: append(testsupport.GitEnv(t), "GIT_AUTHOR_NAME=Chosen Author", "GIT_AUTHOR_EMAIL=chosen@example.invalid")})
	require.NoError(t, err)
	author, err := repo.Author(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Fixture Author", author.Name)
	require.Equal(t, "fixture@example.invalid", author.Email)
}

func TestBranchLockSurvivesDriverExitWhileGitStillRuns(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testsupport.Git(t, root, "init", "--quiet")
	repo, err := git.Open(t.Context(), root, git.Program{Env: testsupport.GitEnv(t)})
	require.NoError(t, err)
	executable, err := exec.LookPath("git")
	require.NoError(t, err)
	started, gate := filepath.Join(root, "started"), filepath.Join(root, "gate")
	wrapper := filepath.Join(root, "git-wrapper")
	script := "#!/bin/sh\n: > " + quote(started) + "\nwhile [ ! -f " + quote(gate) + " ]; do /bin/sleep 0.025; done\nexec " + quote(executable) + " \"$@\"\n"
	testsupport.WriteExecutable(t, wrapper, script)
	t.Cleanup(func() { os.WriteFile(gate, nil, 0600) })
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBranchLockChild$")
	child.Env = append(os.Environ(), "DOCKHAND_BRANCH_LOCK_CHILD="+root, "DOCKHAND_BRANCH_LOCK_GIT="+wrapper)
	require.NoError(t, child.Start())
	defer child.Process.Kill()
	// Upper bounds, as long as a child process may take to start under
	// load, which five seconds wasn't; each ends as soon as it holds.
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, testsupport.Settle, 10*time.Millisecond)
	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, repo.WithBranchLock(ctx, "candidate", func(context.Context) error { t.Error("Git subprocess lost exclusion"); return nil }), context.DeadlineExceeded)
	require.NoError(t, os.WriteFile(gate, nil, 0600))
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Minute)
	defer cancel2()
	require.NoError(t, repo.WithBranchLock(ctx2, "candidate", func(context.Context) error { return nil }))
}

// ReadRef tells a ref that isn't there from a reading that failed, by
// Git 2.40's show-ref --verify, where --exists needs 2.43 (#403): one
// absent is the zero value; a show-ref that fails otherwise, as Git
// exiting 128, an error.
func TestReadRefTellsAbsentFromFailed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testsupport.Git(t, root, "init", "--quiet")
	testsupport.Git(t, root, "commit", "--quiet", "--allow-empty", "-m", "first")
	repo, err := git.Open(t.Context(), root, git.Program{Env: testsupport.GitEnv(t)})
	require.NoError(t, err)
	absent, err := repo.ReadRef(t.Context(), "refs/heads/absent")
	require.NoError(t, err)
	require.Equal(t, git.RefValue{}, absent)

	real, err := exec.LookPath("git")
	require.NoError(t, err)
	failing := filepath.Join(t.TempDir(), "git")
	testsupport.WriteExecutable(t, failing, "#!/bin/sh\nfor a; do [ \"$a\" = show-ref ] && { echo 'fatal: cannot read' >&2; exit 128; }; done\nexec "+real+" \"$@\"\n")
	repo.Executable = failing
	_, err = repo.ReadRef(t.Context(), "refs/heads/absent")
	require.Error(t, err, "a reading that failed isn't an absent ref")

	// Git 2.40 has no show-ref --exists, and says so as an unknown
	// option, exiting 129.
	older := filepath.Join(t.TempDir(), "git")
	testsupport.WriteExecutable(t, older, "#!/bin/sh\nfor a; do [ \"$a\" = --exists ] && { echo \"error: unknown option 'exists'\" >&2; exit 129; }; done\nexec "+real+" \"$@\"\n")
	repo.Executable = older
	absent, err = repo.ReadRef(t.Context(), "refs/heads/absent")
	require.NoError(t, err, "read by what Git 2.40 has")
	require.Equal(t, git.RefValue{}, absent)
}
