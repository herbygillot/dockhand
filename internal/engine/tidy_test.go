package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/herbygillot/dockhand/internal/git"
	"github.com/herbygillot/dockhand/internal/macports"
	"github.com/herbygillot/dockhand/internal/macports/commitmsg"
	"github.com/herbygillot/dockhand/internal/macports/commitrules"
	"github.com/herbygillot/dockhand/internal/macports/treequery"
	"github.com/herbygillot/dockhand/internal/model"
	"github.com/herbygillot/dockhand/internal/store"
	"github.com/herbygillot/dockhand/internal/testsupport"
)

func commitAs(t *testing.T, dir, author, message string) {
	t.Helper()
	name, email, _ := strings.Cut(author, " ")
	testsupport.Git(t, dir, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "-q", "-am", message)
}

func log(t *testing.T, dir string, base model.ObjectID) []string {
	t.Helper()
	out := testsupport.Git(t, dir, "log", "--reverse", "--format=%s", string(base)+"..HEAD")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func TestTidyCommitsAnUpdateUnambiguouslyAndRestoreUndoesIt(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditChecksums, Port: "jq"})
	require.NoError(t, err)

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.False(t, plan.Keep)
	require.Len(t, plan.Groups, 1)
	group := plan.Groups[0]
	require.True(t, group.FromEdits)
	require.True(t, group.Working)
	require.Equal(t, "jq: update to 1.8.1", group.Subject(), "the update's subject, not the checksum refresh's")
	require.Contains(t, group.Message, "\n\nGenerated-By: Dockhand ")
	require.True(t, plan.Unambiguous())
	require.Empty(t, plan.Findings)

	result, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, "tidy-1", result.Checkpoint.Name())
	require.Equal(t, []string{"jq: update to 1.8.1"}, log(t, branch.Worktree, branch.Base))
	require.Empty(t, testsupport.Git(t, branch.Worktree, "status", "--porcelain"), "the files are the commit, and the index agrees")
	require.Equal(t, modelineHead+"name jq\nversion 1.8.1\nchecksums sha256 0000\n", read(t, filepath.Join(branch.Worktree, "textproc/jq/Portfile")))
	require.Equal(t, string(branch.Base), testsupport.Git(t, branch.Worktree, "rev-parse", "refs/dockhand/checkpoints/tidy-1"))

	again, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.True(t, again.Keep, "a tidy branch stays as it is")

	_, _, err = e.Restore(t.Context(), "tidy-1")
	require.NoError(t, err)
	require.Empty(t, log(t, branch.Worktree, branch.Base))
	require.Equal(t, "M textproc/jq/Portfile", testsupport.Git(t, branch.Worktree, "status", "--porcelain"), "the edit reads as uncommitted again")
	_, _, err = e.Restore(t.Context(), "tidy-1")
	require.ErrorContains(t, err, "already restored")
	_, planErr := e.PlanUndo(t.Context(), "tidy-1")
	require.EqualError(t, planErr, err.Error())
}

func TestTidySquashesCorrectionsAndKeepsTheirTrailers(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "update-jq", Here: true})
	require.NoError(t, err)
	dir := branch.Worktree
	portfile := "textproc/jq/Portfile"
	testsupport.WriteFiles(t, dir, map[string]string{portfile: "name jq\nversion 1.8.1\nrevision 1\n"})
	commitAs(t, dir, "Ada ada@example.org", "Update jq")
	testsupport.WriteFiles(t, dir, map[string]string{portfile: "name jq\nversion 1.8.1\nrevision 1\nchecksums x\n"})
	commitAs(t, dir, "Ada ada@example.org", "fix checksums\n\nCloses: https://trac.macports.org/ticket/71234")
	testsupport.WriteFiles(t, dir, map[string]string{portfile: "name jq\nversion 1.8.1\nrevision 1\nchecksums y\n"})
	commitAs(t, dir, "Ada ada@example.org", "oops")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 1)
	group := plan.Groups[0]
	require.False(t, group.FromEdits)
	require.False(t, plan.Unambiguous(), "a person's commits are reviewed before they are rewritten")
	require.Len(t, group.Combines, 3)
	require.Equal(t, "jq: update to 1.8.1\n\nCloses: https://trac.macports.org/ticket/71234\n", group.Message, "no attribution for a person's work")
	require.Equal(t, "Ada", group.Author.Name)
	require.Len(t, plan.Findings, 1)
	require.Equal(t, "revision-after-update", plan.Findings[0].Code)

	result, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, result.Commits, 1)
	require.Equal(t, []string{"jq: update to 1.8.1"}, log(t, dir, branch.Base))
	require.Equal(t, "Ada <ada@example.org>", testsupport.Git(t, dir, "log", "-1", "--format=%an <%ae>"))
}

func TestTidyKeepsAGoodHistoryAndOrdersSeveralPorts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "two", Here: true})
	require.NoError(t, err)
	dir := branch.Worktree
	testsupport.WriteFiles(t, dir, map[string]string{"devel/libharbor/Portfile": "name libharbor\nversion 3\n"})
	commitAs(t, dir, "Ada ada@example.org", "libharbor: update to 3")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.7.1\n# harbor 3\n"})
	commitAs(t, dir, "Ada ada@example.org", "jq: build against libharbor 3")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.True(t, plan.Keep, "two good commits are left alone")

	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 2)
	require.Equal(t, "devel/libharbor", plan.Groups[0].Directory, "history's order")
	require.Equal(t, "libharbor: update to 3", plan.Groups[0].Subject())
	require.Equal(t, "textproc/jq", plan.Groups[1].Directory)
	require.False(t, plan.Groups[1].FromEdits, "the jq commit was a person's edit before dockhand's")
	require.Equal(t, "jq: build against libharbor 3", plan.Groups[1].Subject())
}

func TestTidyAsksWhatItCannotKnow(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "mixed", Here: true})
	require.NoError(t, err)
	dir := branch.Worktree
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.7.1\n# note\n"})
	commitAs(t, dir, "Ada ada@example.org", "wip")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.7.1\n# note 2\n"})
	commitAs(t, dir, "Bo bo@example.org", "more wip")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Blocking(), 2)
	require.Contains(t, plan.Blocking()[0], "needs a subject")
	require.Contains(t, plan.Blocking()[1], "Ada <ada@example.org> and Bo <bo@example.org>")
	_, err = e.ApplyTidy(t.Context(), plan)
	require.ErrorContains(t, err, "can't be applied yet")

	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Squash: true, Message: "jq: note the harbor dependency", Author: "Ada <ada@example.org>"})
	require.NoError(t, err)
	require.Empty(t, plan.Blocking())
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "changed after the plan\n"})
	_, err = e.ApplyTidy(t.Context(), plan)
	require.ErrorIs(t, err, ErrStalePlan)
	testsupport.Git(t, dir, "checkout", "--", ".")

	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Squash: true, Message: "jq: note the harbor dependency", Author: "Ada <ada@example.org>"})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, []string{"jq: note the harbor dependency"}, log(t, dir, branch.Base))

	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.7.1\n# note 3\n"})
	commitAs(t, dir, "Ada ada@example.org", "jq: another note")
	_, _, err = e.Restore(t.Context(), "tidy-1")
	require.ErrorContains(t, err, "has moved on since tidy-1")
	_, planErr := e.PlanUndo(t.Context(), "tidy-1")
	require.EqualError(t, planErr, err.Error())
	_, _, err = e.Restore(t.Context(), "tidy-9")
	require.ErrorContains(t, err, "no checkpoint tidy-9")

	require.NoError(t, e.Store.View(t.Context(), e.Repository, func(r store.Reader) error {
		checkpoints, err := r.Checkpoints(branch.ID)
		require.NoError(t, err)
		require.Len(t, checkpoints, 1)
		return nil
	}))
}

func TestTidyRefusesAMerge(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "merged", Here: true})
	require.NoError(t, err)
	dir := branch.Worktree
	testsupport.Git(t, dir, "switch", "-q", "-c", "side")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/Portfile": "name jq\nversion 2\n"})
	commitAs(t, dir, "Ada ada@example.org", "jq: update to 2")
	testsupport.Git(t, dir, "switch", "-q", branch.Name)
	testsupport.WriteFiles(t, dir, map[string]string{"devel/libharbor/Portfile": "name libharbor\nversion 3\n"})
	commitAs(t, dir, "Ada ada@example.org", "libharbor: update to 3")
	testsupport.Git(t, dir, "-c", "user.name=Ada", "-c", "user.email=ada@example.org", "merge", "-q", "--no-edit", "side")
	_, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.ErrorContains(t, err, "never flattens a merge")
}

// A tidy checkpoint keeps the index it replaced, which can hold a staged
// version neither the old head nor the working files have, and restore
// puts it back, unless something was staged since (Design v3 §8). From
// the 2026-09-25 implementation review.
func TestRestorePutsTheStagedVersionBack(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch := committedUpdate(t, e)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# staged version\n"})
	testsupport.Git(t, branch.Worktree, "add", "textproc/jq/Portfile")
	staged := testsupport.Git(t, branch.Worktree, "show", ":textproc/jq/Portfile")
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# working version\n"})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Squash: true, Message: "jq: update to 1.8.1"})
	require.NoError(t, err)
	tidied, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.NotEmpty(t, tidied.Checkpoint.Index)
	require.NotEqual(t, staged, testsupport.Git(t, branch.Worktree, "show", ":textproc/jq/Portfile"), "tidy leaves the index at its new head")
	require.Equal(t, string(tidied.Checkpoint.Index), testsupport.Git(t, branch.Worktree, "rev-parse", tidied.Checkpoint.IndexRef()+"^{tree}"), "a ref keeps it reachable")

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# staged after tidy\n"})
	testsupport.Git(t, branch.Worktree, "add", "textproc/jq/Portfile")
	_, _, err = e.Restore(t.Context(), tidied.Checkpoint.Name())
	require.ErrorContains(t, err, "dockhand/jq-update has changes staged after "+tidied.Checkpoint.Name())
	_, planErr := e.PlanUndo(t.Context(), tidied.Checkpoint.Name())
	require.EqualError(t, planErr, err.Error())
	testsupport.Git(t, branch.Worktree, "reset", "-q")
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.1\n# working version\n"})

	_, _, err = e.Restore(t.Context(), tidied.Checkpoint.Name())
	require.NoError(t, err)
	require.Equal(t, staged, testsupport.Git(t, branch.Worktree, "show", ":textproc/jq/Portfile"))
	require.Equal(t, "name jq\nversion 1.8.1\n# working version\n", read(t, filepath.Join(branch.Worktree, "textproc/jq/Portfile")), "the working files are untouched")
}

// A person's edit beside dockhand's uncommitted edits keeps their subject,
// the update's though a revision bump followed it, while every line they
// wrote still stands. Lines they didn't write are the person's to change.
// Once one they wrote is gone, as when the version is taken back, the
// subject is the person's to give (the hugo exercise's certigo run,
// finding 2).
func TestAPersonsEditBesideAnUpdateKeepsItsSubject(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditRevbump, Port: "jq", Subject: "rebuild against the new oniguruma"})
	require.NoError(t, err)
	require.Equal(t, modelineHead+"name jq\nversion 1.8.1\nrevision 1\n", read(t, filepath.Join(branch.Worktree, "textproc/jq/Portfile")))
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": modelineHead + "name jq\nversion 1.8.1\nrevision 1\nbuild.args-append VERSION=1.8.1\n"})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 1)
	group := plan.Groups[0]
	require.False(t, group.FromEdits)
	require.Equal(t, "jq: update to 1.8.1", group.Subject(), "the update's, not the revision bump's")
	require.Contains(t, group.Notes, "subject from dockhand's edits, which the other changes leave standing")
	require.Contains(t, group.Notes, "has changes dockhand's commands did not make; review them")
	require.NotContains(t, group.Message, "Generated-By", "the commit isn't dockhand's edits alone")
	require.Empty(t, group.Blocking)
	require.False(t, plan.Unambiguous(), "a person's changes are reviewed")

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": modelineHead + "version 1.8.1\nrevision 1\n"})
	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, "jq: update to 1.8.1", plan.Groups[0].Subject())
	require.Contains(t, plan.Groups[0].Notes, "subject from dockhand's edits, which the other changes leave standing", "a line dockhand didn't write is the person's")

	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\ngo.setup github.com/jqlang/jq 1.8.2 v\nrevision 1\n"})
	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.NotContains(t, plan.Groups[0].Notes, "subject from dockhand's edits, which the other changes leave standing", "the version dockhand wrote is gone")
	require.NotEqual(t, "jq: update to 1.8.1", plan.Groups[0].Subject())
}

// Rearranging tidy's commits so a port comes before one it depends on is
// noted on its commit, as the check of the files orders them; the order
// is still the person's (the libuv run's finding 6).
func TestARegroupPuttingADependentFirstIsNoted(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch := twoPortBranch(t, e)
	usePorts(e, fakePorts{directories: map[string][]macports.PortInfo{
		"textproc/jq": {port("jq", "libharbor")}, "devel/libharbor": {port("libharbor")},
	}})
	// Edits to both, uncommitted, checked as they are: tidy proposes a
	// commit for each.
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"devel/libharbor/Portfile": "name libharbor\nversion 3.1\n", "textproc/jq/Portfile": "name jq\nversion 1.8.2\n"})
	capture, err := e.Capture(t.Context(), CaptureRequest{Branch: branch, Mode: CaptureWorking})
	require.NoError(t, err)
	checkPlan, err := e.PlanCheck(t.Context(), PlanRequest{Revision: capture.Revision, Environments: []model.Environment{tahoeArm}})
	require.NoError(t, err)
	queued, err := e.Enqueue(t.Context(), branch, checkPlan, model.OriginPerson)
	require.NoError(t, err)
	check, err := e.Drive(t.Context(), session(t, e), queued.ID)
	require.NoError(t, err)
	require.Equal(t, model.RunPassed, check.State)

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	order := map[string]int{}
	for i, group := range plan.Groups {
		order[group.Directory] = i + 1
	}
	require.Contains(t, order, "textproc/jq")
	require.Contains(t, order, "devel/libharbor")
	dependentFirst := fmt.Sprintf("%d %d", order["textproc/jq"], order["devel/libharbor"])
	regrouped, err := e.Regroup(t.Context(), plan, dependentFirst, "")
	require.NoError(t, err)
	require.Equal(t, "textproc/jq", regrouped.Groups[0].Directory)
	require.Contains(t, regrouped.Groups[0].Notes, "comes before commit 2, which changes libharbor; jq depends on that port in "+check.Name()+"'s build order")

	dependencyFirst := fmt.Sprintf("%d %d", order["devel/libharbor"], order["textproc/jq"])
	regrouped, err = e.Regroup(t.Context(), plan, dependencyFirst, "")
	require.NoError(t, err)
	for _, group := range regrouped.Groups {
		for _, note := range group.Notes {
			require.NotContains(t, note, "depends on", "the dependency first needs no note")
		}
	}
}

// A version bump made by hand is named by the version the port itself
// declares, not another subport's setup line: git's own version line was
// never read, since git-devel's github.setup came first (the git run's
// finding 5).
func TestTidyNamesAHandMadeBumpByThePortsOwnVersion(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-hand", Here: true})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.2\nsubport jq-devel {\n    github.setup jqlang jq 1.9.0 jq-\n}\n"})
	commitAs(t, branch.Worktree, "Ada ada@example.org", "wip")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 1)
	require.Equal(t, "jq: update to 1.8.2", plan.Groups[0].Subject())
}

// A re-tidy keeps the commits it wouldn't change, as they are: #35044's
// first two commits were written again with the same trees and messages,
// another committer time, so submitting replaced the pull request's
// history rather than adding a commit to it (adding py-flatbuffers,
// finding 3). Once a commit is made anew, those after it are too.
func TestTidyKeepsTheCommitsItWouldntChange(t *testing.T) {
	t.Parallel()
	f := setup(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.1\n"})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "yq: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	first, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Zero(t, first.Kept)
	jq := first.Commits[0]

	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditRevbump, Port: "yq", Subject: "rebuild for jq 1.8.1"})
	require.NoError(t, err)
	plan, err = e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 2, "%+v", plan.Groups)
	second, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, 1, second.Kept)
	require.Equal(t, jq, second.Commits[0], "jq's commit is the one it was")
	require.NotEqual(t, jq, second.Commits[1])
	require.Equal(t, []string{"jq: update to 1.8.1", "yq: rebuild for jq 1.8.1"}, log(t, branch.Worktree, branch.Base))
}

// Once a branch's work is committed, a worktree dockhand made is narrowed
// back to _resources and the ports the branch changes: edit jq widened the
// ov branch's worktree for good (the ov run's finding 6).
func TestTidyNarrowsAWorktreeBackToTheBranchsPorts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	_, err = e.Edit(t.Context(), branch, "libharbor")
	require.NoError(t, err)
	worktree, err := e.openWorktree(t.Context(), branch)
	require.NoError(t, err)
	cone, err := worktree.SparseCone(t.Context())
	require.NoError(t, err)
	require.Contains(t, cone, "devel/libharbor", "edit widened it")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	result, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, []string{"devel/libharbor"}, result.Narrowed)
	cone, err = worktree.SparseCone(t.Context())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"_resources", "textproc/jq"}, cone)
	require.NoDirExists(t, filepath.Join(branch.Worktree, "devel/libharbor"))
}

// A patch the Portfile names, and Git doesn't track, is the port's: tidy
// commits it with the Portfile, where it committed the patchfiles line
// alone and the check 404'd fetching the patch (field testing, net-snmp,
// check-469). Any other untracked file there is left out and said, and a
// named one Git ignores is left out as git add leaves it.
func TestTidyTakesInThePatchesThePortfileNames(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-patch", Here: true})
	require.NoError(t, err)
	dir := branch.Worktree
	common := testsupport.Git(t, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	testsupport.WriteFiles(t, common, map[string]string{"info/exclude": "ignored.diff\n"})
	testsupport.WriteFiles(t, dir, map[string]string{
		"textproc/jq/Portfile":           "name jq\nversion 1.7.1\npatchfiles fix.diff ignored.diff\n",
		"textproc/jq/files/fix.diff":     "fix\n",
		"textproc/jq/files/ignored.diff": "ignored\n",
		"textproc/jq/files/notes.txt":    "notes\n",
	})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, []string{"textproc/jq/files/fix.diff"}, plan.Taken)
	require.Equal(t, []string{"textproc/jq/files/notes.txt"}, plan.LeftOut)
	require.Equal(t, []string{"textproc/jq/files/ignored.diff"}, plan.Ignored)
	require.Len(t, plan.Groups, 1)
	require.ElementsMatch(t, []string{"textproc/jq/Portfile", "textproc/jq/files/fix.diff"}, plan.Groups[0].Paths)
	plan.Groups[0].SetSubject("jq: fix the build")

	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/files/fix.diff": "fix, again\n"})
	_, err = e.ApplyTidy(t.Context(), plan)
	require.ErrorIs(t, err, ErrStalePlan, "the patch changed after the plan")
	testsupport.WriteFiles(t, dir, map[string]string{"textproc/jq/files/fix.diff": "fix\n"})

	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, "textproc/jq/Portfile\ntextproc/jq/files/fix.diff", testsupport.Git(t, dir, "show", "--format=", "--name-only", "HEAD"))
	require.Equal(t, "?? textproc/jq/files/notes.txt", testsupport.Git(t, dir, "status", "--porcelain"))

	again, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.True(t, again.Keep)
	require.Equal(t, []string{"textproc/jq/files/notes.txt"}, again.LeftOut, "still uncommitted, and said")
}

// definedAt names the ports textproc/terraform defines at each commit, as
// each one's index would: the branch's head adds terraform-1.17.
type definedAt map[model.ObjectID][]string

func (definedAt) Dependents(context.Context, model.Source, []string) ([]treequery.Dependent, error) {
	return nil, nil
}

func (d definedAt) PortsDefined(_ context.Context, source model.Source, _ []string) (map[string][]string, error) {
	return map[string][]string{"sysutils/terraform": d[source.Commit]}, nil
}

// subject-port reads the ports a directory defines at the branch's head
// too, so a commit naming the subport it adds names its port; one naming
// no port of the directory is still flagged (the docs dig's I21).
func TestASubjectMayNameTheSubportTheBranchAdds(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := f.open(t)
	useDependents(e, definedAt{"base": {"terraform", "terraform-1.16"}, "head": {"terraform", "terraform-1.16", "terraform-1.17"}})
	history := []git.HistoryCommit{
		{ID: "1111111", Message: "terraform-1.17: new subport\n", Paths: []string{"sysutils/terraform/Portfile"}},
		{ID: "2222222", Message: "terraform-2.0: new subport\n", Paths: []string{"sysutils/terraform/Portfile"}},
	}
	findings := commitrules.CheckCommits(e.ruleCommits(t.Context(), model.Source{Commit: "base"}, model.Source{Commit: "head"}, history))
	var flagged []string
	for _, finding := range findings {
		if finding.Code == "subject-port" {
			flagged = append(flagged, finding.Commit)
		}
	}
	require.Equal(t, []string{"2222222"}, flagged, "terraform-1.17 is the head's, and terraform-2.0 is nobody's")
}

// A port can satisfy a dependency on another where MacPorts evaluates its
// conflicts as naming it: a -devel sibling, or one the survey names, as
// pkgconf for pkgconfig (the review survey's §5); with the path-style
// spec the tree writes most for it, and nothing where it writes none.
func TestAProviderIsAPortWhoseConflictsNameIt(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := f.open(t)
	conflicts := func(name, of string) macports.PortInfo {
		info := port(name)
		info.Options["conflicts"] = of
		return info
	}
	usePorts(e, fakePorts{directories: map[string][]macports.PortInfo{
		"devel/pkgconf": {conflicts("pkgconf", "pkgconfig")},
		"devel/libfoo":  {port("libfoo"), conflicts("libfoo-devel", "libfoo")},
		"devel/libbar":  {port("libbar"), port("libbar-devel")},
		"devel/gettext": {port("gettext")},
	}})
	testsupport.WriteFiles(t, f.clone, map[string]string{
		"devel/wharf/Portfile": "name wharf\ndepends_build path:bin/pkg-config:pkgconfig\ndepends_lib path:lib/libfoo.dylib:libfoo path:lib/libbar.dylib:libbar\n",
		"devel/dock/Portfile":  "name dock\ndepends_build path:bin/pkg-config:pkgconfig\n",
		"devel/pier/Portfile":  "name pier\ndepends_build path:lib/pkgconfig/x.pc:pkgconfig\n",
	})
	testsupport.Git(t, f.clone, "add", "-A")
	testsupport.Git(t, f.clone, "commit", "-q", "-m", "ports")
	tree := testsupport.Git(t, f.clone, "rev-parse", "HEAD^{tree}")
	providers := e.providers(t.Context(), tree)
	others, spec := providers("pkgconfig")
	require.Equal(t, []string{"pkgconf"}, others)
	require.Equal(t, "path:bin/pkg-config:pkgconfig", spec, "the one the tree writes most")
	others, spec = providers("libfoo")
	require.Equal(t, []string{"libfoo-devel"}, others)
	require.Equal(t, "path:lib/libfoo.dylib:libfoo", spec)
	others, _ = providers("libbar")
	require.Empty(t, others, "a sibling that doesn't conflict provides nothing it says")
	_, spec = providers("gettext")
	require.Empty(t, spec, "the tree writes it path-style nowhere")
}

// A hand edit's trailing spaces and swallowing \ are committed fixed by
// tidy, as dockhand's own edits, and the working files with them; its
// untouched neighbours stay as they were (the person's "we should have
// Dockhand do those", 2026-10-27).
func TestTidyFixesTheLintFindingsOnTheLinesABranchTouches(t *testing.T) {
	t.Parallel()
	f := setup(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"textproc/yq/Portfile": "name yq \nversion 4.54.1\n"})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "yq: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "yq-hand"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/yq/Portfile": "name yq \nversion 4.54.2  \ndepends_lib port:jq \\\nuse_configure no\n"})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, []string{"textproc/yq/Portfile: removed trailing whitespace on line 2",
		`textproc/yq/Portfile: dropped the \ ending line 3, which carried the next line's option into its command`}, plan.Fixed)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	want := "name yq \nversion 4.54.2\ndepends_lib port:jq\nuse_configure no\n"
	require.Equal(t, strings.TrimSuffix(want, "\n"), testsupport.Git(t, branch.Worktree, "show", "HEAD:textproc/yq/Portfile"))
	written, err := os.ReadFile(filepath.Join(branch.Worktree, "textproc/yq/Portfile"))
	require.NoError(t, err)
	require.Equal(t, want, string(written))
	require.Empty(t, testsupport.Git(t, branch.Worktree, "status", "--porcelain"))
}

func TestTidyAddsAndReportsAMissingPortfileFinalNewline(t *testing.T) {
	t.Parallel()
	f := setup(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.1\n"})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "yq: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "yq-hand"})
	require.NoError(t, err)
	const edited = "name yq\nversion 4.54.2"
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/yq/Portfile": edited})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Attended: true})
	require.NoError(t, err)
	require.Equal(t, []string{"textproc/yq/Portfile: added the final newline"}, plan.Fixed)
	working, err := os.ReadFile(filepath.Join(branch.Worktree, "textproc/yq/Portfile"))
	require.NoError(t, err)
	require.Equal(t, edited, string(working), "planning reports the rewrite without writing it")

	saved, err := plan.Save()
	require.NoError(t, err)
	loaded, err := e.LoadTidyPlan(t.Context(), saved)
	require.NoError(t, err)
	require.Equal(t, plan.Fixed, loaded.Fixed)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	working, err = os.ReadFile(filepath.Join(branch.Worktree, "textproc/yq/Portfile"))
	require.NoError(t, err)
	require.Equal(t, edited+"\n", string(working))
}

func TestUpdateLeavesMissingPortfileFinalNewlineForTidy(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update", Here: true})
	require.NoError(t, err)
	const portfile = "textproc/jq/Portfile"
	const before = "name jq\nversion 1.7.1"
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{portfile: before})

	update, err := e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	require.Empty(t, update.Fixed)
	const updated = modelineHead + "name jq\nversion 1.8.1"
	require.Equal(t, updated, read(t, filepath.Join(branch.Worktree, portfile)))

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Attended: true})
	require.NoError(t, err)
	require.Equal(t, []string{portfile + ": added the final newline"}, plan.Fixed)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Equal(t, updated+"\n", read(t, filepath.Join(branch.Worktree, portfile)))
}

func TestTidyLeavesExistingAndMultipleFinalNewlinesAlone(t *testing.T) {
	t.Parallel()
	for _, after := range []string{
		"name jq\nversion 1.8.1\n",
		"name jq\nversion 1.8.1\n\n\n",
	} {
		t.Run(fmt.Sprintf("%d trailing newlines", strings.Count(after[strings.LastIndex(after, "version"):], "\n")), func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			e, _ := f.withPreparer(t)
			branch, err := e.Start(t.Context(), StartRequest{Name: "jq-hand", Here: true})
			require.NoError(t, err)
			testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": after})

			plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Attended: true})
			require.NoError(t, err)
			require.Empty(t, plan.Fixed)
			_, err = e.ApplyTidy(t.Context(), plan)
			require.NoError(t, err)
			require.Equal(t, after, read(t, filepath.Join(branch.Worktree, "textproc/jq/Portfile")))
		})
	}
}

// The survey's other lint-shaped findings are said among tidy's findings,
// as notices holding nothing: a file the change adds under files/ that the
// Portfile doesn't name among them.
func TestTidySaysTheLintShapedNotices(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-hand", Here: true})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{
		"textproc/jq/Portfile":         "name jq\nversion 1.7.1\nlicense BSD-3-Clause\npatchfiles fix.diff\n",
		"textproc/jq/files/fix.diff":   "fix\n",
		"textproc/jq/files/stray.diff": "stray\n",
	})
	testsupport.Git(t, branch.Worktree, "add", "-A")
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	var codes []string
	for _, finding := range plan.Findings {
		codes = append(codes, finding.Code+" "+finding.Where)
	}
	require.ElementsMatch(t, []string{"license-spdx textproc/jq/Portfile:3", "unreferenced-file textproc/jq/files/stray.diff"}, codes)
}

// A saved plan is loaded with the working files as tidy takes them, its
// lint fixes among them: one with a fix read as stale, its files edited.
func TestASavedPlanWithLintFixesApplies(t *testing.T) {
	t.Parallel()
	f := setup(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.1\n"})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "yq: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "yq-hand"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.2  \n"})
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	plan.Groups[0].SetSubject("yq: update to 4.54.2")
	data, err := plan.Save()
	require.NoError(t, err)
	loaded, err := e.LoadTidyPlan(t.Context(), data)
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	// What was applied is the saved plan: its subject, and the lint fix
	// that takes the trailing spaces (#294).
	require.Equal(t, "yq: update to 4.54.2", testsupport.Git(t, branch.Worktree, "log", "-1", "--format=%s"))
	require.Equal(t, "name yq\nversion 4.54.2", testsupport.Git(t, branch.Worktree, "show", "HEAD:textproc/yq/Portfile"))
}

func savedPlanWithFinalNewline(t *testing.T, attended bool) (*Engine, model.Branch, []byte) {
	t.Helper()
	f := setup(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.1\n"})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "yq: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "yq-hand"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/yq/Portfile": "name yq\nversion 4.54.2"})
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Attended: attended})
	require.NoError(t, err)
	data, err := plan.Save()
	require.NoError(t, err)
	return e, branch, data
}

func TestASavedAttendedPlanWithFinalNewlineApplies(t *testing.T) {
	t.Parallel()
	e, branch, data := savedPlanWithFinalNewline(t, true)
	require.Contains(t, string(data), "attended = true")
	loaded, err := e.LoadTidyPlan(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, []string{"textproc/yq/Portfile: added the final newline"}, loaded.Fixed)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	require.Equal(t, "name yq\nversion 4.54.2\n", read(t, filepath.Join(branch.Worktree, "textproc/yq/Portfile")))
}

func TestASavedTidyPlanWithChangedAttendanceIsStale(t *testing.T) {
	t.Parallel()
	e, _, data := savedPlanWithFinalNewline(t, true)
	changed := strings.Replace(string(data), "attended = true", "attended = false", 1)
	require.NotEqual(t, string(data), changed, "the saved form records the attendance mode")
	_, err := e.LoadTidyPlan(t.Context(), []byte(changed))
	require.ErrorIs(t, err, ErrStalePlan)
	require.ErrorContains(t, err, "its files were edited")
}

func TestASavedPlanWithoutAttendanceIsUnattended(t *testing.T) {
	t.Parallel()
	e, branch, data := savedPlanWithFinalNewline(t, false)
	legacy := strings.Replace(string(data), "attended = false\n", "", 1)
	require.NotEqual(t, string(data), legacy, "the saved form records false for new plans")
	loaded, err := e.LoadTidyPlan(t.Context(), []byte(legacy))
	require.NoError(t, err)
	require.Empty(t, loaded.Fixed)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	require.Equal(t, "name yq\nversion 4.54.2", read(t, filepath.Join(branch.Worktree, "textproc/yq/Portfile")))
}

// tidy --restyle restyles a misaligned Portfile whole, in one commit of
// its own, last, each subport evaluating as it did; a plain tidy leaves
// the misalignment (the person's "that can be done as a separate commit
// … behind a flag", 2026-10-27).
func TestTidyRestyleMakesOneCommitThatEvaluatesTheSame(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.options.Tclsh = testsupport.MacPortsTclsh(t)
	testsupport.WriteFiles(t, f.upstream, map[string]string{"devel/zdemo/Portfile": zdemo("0", "2.0")})
	testsupport.Git(t, f.upstream, "add", ".")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "zdemo: new port")
	e := f.open(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "zdemo-hand"})
	require.NoError(t, err)
	misaligned := strings.Replace(zdemo("0", "2.1"), "license MIT\nmaintainers nomaintainer\n", "license             MIT\nmaintainers    nomaintainer\n", 1)
	misaligned = strings.Replace(misaligned, "    revision 0\n", "  revision 0\n", 1)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"devel/zdemo/Portfile": misaligned})

	plain, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Nil(t, plain.Restyle, "nothing restyles unasked")

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Restyle: true})
	require.NoError(t, err)
	require.Empty(t, plan.NotRestyled)
	require.NotNil(t, plan.Restyle)
	require.Equal(t, "zdemo: whitespace", plan.Restyle.Subject())
	require.Equal(t, []string{"devel/zdemo/Portfile"}, plan.Restyle.Paths)
	plan.Groups[0].SetSubject("zdemo-devel: update to 2.1")
	result, err := e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, result.Commits, 2)
	require.Equal(t, []string{"zdemo-devel: update to 2.1", "zdemo: whitespace"}, log(t, branch.Worktree, branch.Base))
	restyled := testsupport.Git(t, branch.Worktree, "show", "HEAD:devel/zdemo/Portfile")
	require.Contains(t, restyled, "license     MIT\nmaintainers nomaintainer\n")
	require.Contains(t, restyled, "\n    revision 0\n")
	require.Contains(t, testsupport.Git(t, branch.Worktree, "show", "HEAD~1:devel/zdemo/Portfile"), "maintainers    nomaintainer", "the change's commit is as written")
	require.Empty(t, testsupport.Git(t, branch.Worktree, "status", "--porcelain"), "the working files are the restyled ones")
}

// A saved plan whose branch takes an untracked patch patchfiles names
// applies: rc6 read it as stale, its files edited, since the plan held
// the patch and the working files' tree didn't.
func TestASavedPlanTakingAnUntrackedPatchApplies(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-patch"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{
		"textproc/jq/Portfile":       "name jq\nversion 1.7.1\npatchfiles fix.diff\n",
		"textproc/jq/files/fix.diff": "fix\n",
	})
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Equal(t, []string{"textproc/jq/files/fix.diff"}, plan.Taken)
	plan.Groups[0].SetSubject("jq: fix the build")
	data, err := plan.Save()
	require.NoError(t, err)
	loaded, err := e.LoadTidyPlan(t.Context(), data)
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	require.Equal(t, "textproc/jq/Portfile\ntextproc/jq/files/fix.diff", testsupport.Git(t, branch.Worktree, "show", "--format=", "--name-only", "HEAD"))
}

// Updates of several subports of one directory are named each in the
// subject tidy writes for dockhand's edits, where the last update's
// subject named one alone (field testing on v0.5.0, kubectl).
func TestAChainOfSubportUpdatesNamesEach(t *testing.T) {
	t.Parallel()
	edits := []model.Edit{
		{Kind: model.EditUpdate, Port: "kubectl-1.37", Subject: "kubectl-1.37: update to 1.37.2"},
		{Kind: model.EditUpdate, Port: "kubectl-1.36", Subject: "kubectl-1.36: update to 1.36.9"},
		{Kind: model.EditUpdate, Port: "kubectl-1.34", Subject: "kubectl-1.34: update to 1.34.13"},
	}
	require.Equal(t, "kubectl-1.34, kubectl-1.36, kubectl-1.37: update to 1.34.13, 1.36.9, 1.37.2", chainSubject(edits))
	require.Equal(t, "kubectl-1.37: update to 1.37.2", chainSubject(edits[:1]))
}

// The person's own message for dockhand's edits, given to tidy --squash
// --message, is kept by the next tidy, as ship's: ship rewrote kubectl's
// four subports' commit as the last update's subject, since a warning
// about the long subject made tidy plan the commit anew (field testing on
// v0.5.0).
func TestTidyKeepsThePersonsMessageForDockhandsEdits(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-update"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: branch, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	message := "jq: update to 1.8.1, the release that fixes the parser and more besides"
	squashed, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Squash: true, Message: message})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), squashed)
	require.NoError(t, err)
	written := testsupport.Git(t, branch.Worktree, "log", "-1", "--format=%B")
	// A squash of dockhand's edits alone carries its Generated-By, as
	// their commit would (field testing's notes from the curl fix, note
	// 11).
	require.True(t, commitmsg.Attributed(written), "Generated-By kept: %s", written)

	again, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.True(t, again.Keep, "the commits stand, with the long subject's warning: %+v", again.Groups)
	require.NotEmpty(t, again.Warnings)
	require.Equal(t, strings.TrimSpace(written), strings.TrimSpace(again.Groups[0].Message))
}

// Updates of two subports of one Portfile, dockhand's alone, are a commit
// each, in the order made, titled for each subport, the first's tree the
// file as its update left it (field testing's kubectl, on v0.5.0); a tidy
// again keeps them.
func TestTidyCommitsEachSubportsUpdate(t *testing.T) {
	t.Parallel()
	f := setup(t)
	base := "name kubectl\nsubport kubectl-1.34 {\n    version 1.34.1\n}\nsubport kubectl-1.35 {\n    version 1.35.1\n}\n"
	testsupport.WriteFiles(t, f.upstream, map[string]string{"sysutils/kubectl/Portfile": base})
	testsupport.Git(t, f.upstream, "add", "-A")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "kubectl: new port")
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "kubectl-subports"})
	require.NoError(t, err)
	first := strings.Replace(base, "1.34.1", "1.34.13", 1)
	second := strings.Replace(first, "1.35.1", "1.35.9", 1)
	blob := func(text string) model.ObjectID {
		id, err := e.Repo.WriteBlob(t.Context(), []byte(text))
		require.NoError(t, err)
		return model.ObjectID(id)
	}
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error {
		for i, edit := range []model.Edit{
			{Port: "kubectl-1.34", Subject: "kubectl-1.34: update to 1.34.13", Files: []model.EditedFile{{Path: "sysutils/kubectl/Portfile", Before: blob(base), After: blob(first)}}},
			{Port: "kubectl-1.35", Subject: "kubectl-1.35: update to 1.35.9", Files: []model.EditedFile{{Path: "sysutils/kubectl/Portfile", Before: blob(first), After: blob(second)}}},
		} {
			edit.ID, edit.Branch, edit.Kind, edit.Directory, edit.At, edit.Written = model.EditID(fmt.Sprint("ed_", i)), branch.ID, model.EditUpdate, "sysutils/kubectl", at, at
			if err := tx.AddEdit(edit); err != nil {
				return err
			}
		}
		return nil
	}))
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"sysutils/kubectl/Portfile": second})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.Len(t, plan.Groups, 2)
	require.True(t, plan.Unambiguous(), "dockhand's own edits: %+v", plan.Groups)
	// Saved, the steps keep their trees.
	data, err := plan.Save()
	require.NoError(t, err)
	loaded, err := e.LoadTidyPlan(t.Context(), data)
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), loaded)
	require.NoError(t, err)
	require.Equal(t, []string{"kubectl-1.34: update to 1.34.13", "kubectl-1.35: update to 1.35.9"}, log(t, branch.Worktree, branch.Base))
	require.Equal(t, strings.TrimSuffix(first, "\n"), testsupport.Git(t, branch.Worktree, "show", "HEAD~1:sysutils/kubectl/Portfile"))
	require.Equal(t, strings.TrimSuffix(second, "\n"), testsupport.Git(t, branch.Worktree, "show", "HEAD:sysutils/kubectl/Portfile"))

	again, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	require.True(t, reproduces(again.Groups, again.History), "the commits stand: %+v", again.Groups)

	_, err = plan.Regroup("2 1", "")
	require.ErrorContains(t, err, "keep them in their original order")
}

// Tidy refuses a branch that doesn't descend from the base its record
// keeps, as one moved off it behind dockhand's back, and says to rebase,
// where it would have read another history as the branch's.
func TestTidyRefusesABranchOffItsRecordedBase(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, _ := updated(t, e)
	stray := testsupport.Git(t, branch.Worktree, "commit-tree", "HEAD^{tree}", "-m", "elsewhere")
	current, err := e.Branch(t.Context(), branch.ID)
	require.NoError(t, err)
	current.Base = model.ObjectID(stray)
	require.NoError(t, e.Store.Update(t.Context(), e.Repository, func(tx store.Tx) error { return tx.UpdateBranch(current) }))
	_, err = e.PlanTidy(t.Context(), TidyRequest{Branch: current})
	require.ErrorContains(t, err, branch.Name+" does not descend from its recorded base "+model.ObjectID(stray).Short()+"; rebase it onto master first")
}

// A plan applied after something was staged, which the plan's commits
// don't hold, is refused, nothing moving, rather than lose the staged
// change; the plan made again applies.
func TestTidyRefusesAPlanStaleBySomethingStaged(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, plan := updated(t, e)
	require.NotEmpty(t, plan.Index)
	testsupport.Git(t, branch.Worktree, "add", "textproc/jq/Portfile")
	_, err := e.ApplyTidy(t.Context(), plan)
	require.ErrorIs(t, err, ErrStalePlan)
	require.ErrorContains(t, err, "something was staged since the plan was made; run dockhand tidy again")
	require.Equal(t, string(branch.Base), testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"), "nothing moved")
	again, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), again)
	require.NoError(t, err)
}

// Commits that would end at another tree than the working files' are
// refused before the branch moves: the check that a plan's groups cover
// every change, which no plan dockhand makes fails, here one whose group
// lost its paths.
func TestTidyRefusesCommitsThatDontEndAtTheWorkingFiles(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, plan := updated(t, e)
	require.NotEmpty(t, plan.Groups)
	plan.Groups[0].Paths = nil
	_, err := e.ApplyTidy(t.Context(), plan)
	require.ErrorContains(t, err, "the tidied commits end at tree ")
	require.ErrorContains(t, err, "not the working files' "+plan.Final+"; nothing was changed")
	require.Equal(t, string(branch.Base), testsupport.Git(t, branch.Worktree, "rev-parse", "HEAD"), "nothing moved")
	require.Empty(t, testsupport.Git(t, branch.Worktree, "for-each-ref", "refs/dockhand/checkpoints/"), "no checkpoint was taken")
}

// A squash of a hand edit alone carries no Generated-By; one of
// dockhand's update with a hand edit beside it keeps it, with --message or
// without, since the commit still holds what dockhand wrote, its preview
// saying it keeps it (field testing's atuin and fd, 2026-11-04, replacing
// the curl fix's note 11's rule).
func TestASquashKeepsGeneratedByWhereDockhandsEditsAreIn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e, _ := f.withPreparer(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "jq-fix"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"textproc/jq/Portfile": "name jq\nversion 1.8.0\nrevision 1\n# a hand fix\n"})
	squashed, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Squash: true, Message: "jq: fix the build by hand"})
	require.NoError(t, err)
	require.Len(t, squashed.Groups, 1)
	require.False(t, commitmsg.Attributed(squashed.Groups[0].Message), "a hand edit: %s", squashed.Groups[0].Message)

	both, err := e.Start(t.Context(), StartRequest{Name: "jq-both"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: both, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	testsupport.WriteFiles(t, both.Worktree, map[string]string{"devel/libharbor/Portfile": "name libharbor\nversion 2\n# a hand fix\n"})
	squashed, err = e.PlanTidy(t.Context(), TidyRequest{Branch: both, Squash: true, Message: "jq: update to 1.8.1, with libharbor fixed by hand"})
	require.NoError(t, err)
	require.True(t, commitmsg.Attributed(squashed.Groups[0].Message), "dockhand's update beside a hand edit: %s", squashed.Groups[0].Message)

	// ship's update committed with its trailer, a hand line added after,
	// and squashed with no --message, as field testing's atuin was.
	shipped, err := e.Start(t.Context(), StartRequest{Name: "jq-shipped"})
	require.NoError(t, err)
	_, err = e.Update(t.Context(), UpdateRequest{Branch: shipped, Action: model.EditUpdate, Port: "jq"})
	require.NoError(t, err)
	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: shipped})
	require.NoError(t, err)
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	require.True(t, commitmsg.Attributed(testsupport.Git(t, shipped.Worktree, "log", "-1", "--format=%B")))
	portfile := filepath.Join(shipped.Worktree, "textproc/jq/Portfile")
	text, err := os.ReadFile(portfile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(portfile, append(text, []byte("depends_lib-append port:libiconv\n")...), 0o644))
	squashed, err = e.PlanTidy(t.Context(), TidyRequest{Branch: shipped, Squash: true})
	require.NoError(t, err)
	require.Len(t, squashed.Groups, 1)
	require.True(t, commitmsg.Attributed(squashed.Groups[0].Message), "kept with no --message: %s", squashed.Groups[0].Message)
	keeps, adds := squashed.Groups[0].Trailers()
	require.True(t, slices.ContainsFunc(keeps, commitmsg.IsAttribution), "the preview says it keeps it: %v", keeps)
	require.Empty(t, adds)
}

// tidy --restyle writes each port: dependency the path-style rule would
// offer a form for as the tree writes it, at the top and in a variant, in
// a commit of its own after the whitespace one, each port depending on
// the same ports; a path: entry and one through a variable are left, and
// the notice no longer fires on what it rewrote.
func TestTidyRestyleWritesPathStyleDependencies(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.options.Tclsh = testsupport.MacPortsTclsh(t)
	port := func(name, extra string) string {
		return "PortSystem 1.0\nname " + name + "\nversion 1.0\ncategories devel\nlicense MIT\nmaintainers nomaintainer\n" +
			"homepage https://example.invalid\ndescription demo\nlong_description demo\nmaster_sites https://example.invalid/releases\n" +
			"checksums sha256 " + strings.Repeat("a", 64) + " size 10\n" + extra
	}
	testsupport.WriteFiles(t, f.upstream, map[string]string{
		"devel/zdemo/Portfile":   port("zdemo", ""),
		"devel/pkgconf/Portfile": port("pkgconf", "conflicts pkgconfig\n"),
		"devel/other/Portfile":   port("other", "depends_build path:bin/pkg-config:pkgconfig\n"),
	})
	testsupport.Git(t, f.upstream, "add", ".")
	testsupport.Git(t, f.upstream, "commit", "-q", "-m", "the ports")
	e := f.open(t)
	branch, err := e.Start(t.Context(), StartRequest{Name: "zdemo-hand"})
	require.NoError(t, err)
	written := port("zdemo", "set pc port:pkgconfig\ndepends_build port:pkgconfig port:cmake\ndepends_lib-append path:lib/libz.dylib:zlib ${pc}\n"+
		"variant docs description {docs} {\n    depends_build-append port:pkgconfig\n}\n")
	testsupport.WriteFiles(t, branch.Worktree, map[string]string{"devel/zdemo/Portfile": written})

	plan, err := e.PlanTidy(t.Context(), TidyRequest{Branch: branch, Restyle: true})
	require.NoError(t, err)
	require.Empty(t, plan.NotRestyled)
	require.NotNil(t, plan.PathStyle)
	require.Equal(t, "zdemo: path-style dependencies", plan.PathStyle.Subject())
	require.Contains(t, plan.PathStyle.Message, "Writes pkgconfig as path:bin/pkg-config:pkgconfig, which pkgconf\nsatisfies too.", "wrapped as the commit rules ask (#404)")
	require.Equal(t, []string{"rewritten by --restyle, each port depending on the same ports"}, plan.PathStyle.Notes)
	var subjects []string
	for _, group := range plan.Series() {
		subjects = append(subjects, group.Subject())
	}
	require.Equal(t, "zdemo: path-style dependencies", subjects[len(subjects)-1], "last of the series")

	plan.Groups[0].SetSubject("zdemo: depend on pkgconfig")
	_, err = e.ApplyTidy(t.Context(), plan)
	require.NoError(t, err)
	styled := testsupport.Git(t, branch.Worktree, "show", "HEAD:devel/zdemo/Portfile")
	require.Contains(t, styled, "depends_build")
	require.Contains(t, styled, "path:bin/pkg-config:pkgconfig port:cmake\n", "at the top, cmake left as no other port provides it")
	require.Contains(t, styled, "depends_build-append path:bin/pkg-config:pkgconfig\n}", "in the variant")
	require.Contains(t, styled, "set pc port:pkgconfig\n", "a word not in a depends_ option is left")
	require.Contains(t, styled, "path:lib/libz.dylib:zlib ${pc}\n", "a path: entry and a variable left")
	require.Empty(t, testsupport.Git(t, branch.Worktree, "status", "--porcelain"), "the working files are the path-styled ones")

	// The notice reads only port: entries, so it has nothing left to say.
	before := port("zdemo", "")
	require.Empty(t, commitrules.CheckDependencies([]commitrules.Portfile{{Path: "devel/zdemo/Portfile", Before: before, After: styled}}, e.providers(t.Context(), string(branch.Base))))
}
